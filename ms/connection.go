// Copyright 2014 Daniel Theophanes.
// Use of this source code is governed by a zlib-style
// license that can be found in the LICENSE file.

package ms

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kardianos/rdb"
	"github.com/kardianos/rdb/internal/uconv"
	"github.com/kardianos/rdb/ms/aecrypt"
	"github.com/kardianos/rdb/semver"

	"errors"
)

const (
	debugToken = false
	debugAPI   = false
	debugProto = false
)

type Connection struct {
	pw *PacketWriter
	pr *PacketReader

	wc      net.Conn
	onClose chan struct{} // Close to when connection closes

	// cancelMu orders the end of a query against its cancel. done closes
	// qdone under it, and the cancel watcher sends an attention only while
	// holding it with qdone still open, so no attention goes out for a query
	// that has ended.
	cancelMu sync.Mutex
	qdone    chan struct{} // Closed when the current query ends.
	// attnOwed is set while the server owes an acknowledgment of an attention
	// (a DONE with DONE_ATTN). An attention that crosses the end of its query
	// is acknowledged in a message of its own, read before the next request.
	attnOwed atomic.Bool

	syncClose sync.Mutex
	status    rdb.DriverConnStatus

	available bool
	resetNext bool
	levelSet  bool // A transaction began with an isolation level; reset does not undo it.

	ProductVersion  *semver.Version
	ProtocolVersion *semver.Version
	Encrypted       bool
	// PacketSize is the packet size the server granted at login, which
	// packets are framed and read at.
	PacketSize int

	mr     *MessageReader
	val    rdb.DriverValuer
	col    []*SQLColumn
	params []rdb.Param

	allHeaders            []byte
	allHeaderNumberOffset int

	currentTransaction uint64
	// tranEnd is the first transaction notice to end a transaction since
	// this connection began one: envCommitTran or envRollbackTran, or 0 while
	// it is open. A batch may commit or roll back on its own, and an error
	// may make the server roll back.
	tranEnd byte

	opened              time.Time
	defaultResetTimeout time.Duration
	rollbackTimeout     time.Duration

	// Holds a PLP value's chunks joined, so msgBuf reuse in fill() cannot
	// clobber them.
	plpScratch []byte

	// UTF-8 support state.
	utf8Negotiated    bool    // Server acknowledged UTF8_SUPPORT in FEATUREEXTACK.
	paramCollation    [5]byte // Collation bytes to send with text parameters.
	preferUTF8Varchar bool    // Config opt-in: use varchar (UTF-8) instead of nvarchar (UTF-16).

	// Always Encrypted state.
	columnKeys []*aecrypt.Key // Configured column encryption keys.
	ae         bool           // Server took column encryption at login.

	// Reused per-field value to avoid heap-allocating DriverValue on every cell.
	dv rdb.DriverValue
	// Reused UTF-8 decode output for NChar fields (paired with MustCopy).
	utf8Scratch []byte
	// NBCROW null bitmap scratch: 16 bytes covers 128 columns (almost all
	// result sets). Wider metadata falls back to a heap copy.
	nbcNullScratch [16]byte
}

func NewConnection(c net.Conn, defaultResetTimeout, RollbackTimeout time.Duration) *Connection {
	if RollbackTimeout <= 0 {
		RollbackTimeout = time.Second * 30
	}
	tds := &Connection{
		wc:      c,
		opened:  time.Now(),
		onClose: make(chan struct{}),

		defaultResetTimeout: defaultResetTimeout,
		rollbackTimeout:     RollbackTimeout,
	}
	tds.setTransport(c)
	return tds
}

// setTransport reads and writes packets on c from here on, at the default
// packet size until the login grants another.
func (tds *Connection) setTransport(c net.Conn) {
	tds.pw = NewPacketWriter(c)
	tds.pw.cancelTimeout = tds.rollbackTimeout
	tds.pr = NewPacketReader(c)
	tds.PacketSize = defaultPacketSize
}

// setPacketSize frames and reads packets at the size the server granted in
// the login response (zero if it sent none, which keeps the default). Both
// sides use it from the message after the login response (MS-TDS 2.2.7.9).
func (tds *Connection) setPacketSize(size int) {
	if size == 0 {
		return
	}
	tds.PacketSize = size
	tds.pw.setPacketSize(size)
	tds.pr.setPacketSize(size)
}

// setupUTF8 configures UTF-8 state based on the server's login response.
func (tds *Connection) setupUTF8(si *ServerInfo) {
	tds.utf8Negotiated = si.UTF8Supported
	if tds.preferUTF8Varchar && tds.utf8Negotiated {
		// When sending varchar parameters with raw UTF-8 bytes (because
		// adjustParamType remaps nvarchar to varchar), the parameter collation
		// must indicate UTF-8. Otherwise the server interprets the bytes
		// using the default non-UTF-8 codepage (e.g. Windows-1252).
		tds.paramCollation = DefaultUTF8Collation().Encode()
	} else {
		tds.paramCollation = DefaultCollation().Encode()
	}
}

// adjustParamType remaps nvarchar/nchar parameter types to varchar/char
// when UTF-8 varchar mode is active. This avoids the UTF-8 → UTF-16LE
// conversion for string parameters, since Go strings are natively UTF-8.
func (tds *Connection) adjustParamType(paramType rdb.Type) rdb.Type {
	if !tds.preferUTF8Varchar || !tds.utf8Negotiated {
		return paramType
	}
	switch paramType {
	case rdb.TypeVarChar, rdb.Text:
		return rdb.TypeAnsiVarChar
	case rdb.TypeChar:
		return rdb.TypeAnsiChar
	}
	return paramType
}

func (tds *Connection) SetAvailable(available bool) {
	tds.available = available
}
func (tds *Connection) Available() bool {
	return tds.available
}

func (tds *Connection) getAllHeaders() []byte {
	binary.LittleEndian.PutUint64(tds.allHeaders[tds.allHeaderNumberOffset:], tds.currentTransaction)
	return tds.allHeaders
}

func (tds *Connection) Open(ctx context.Context, config *rdb.Config) (*ServerInfo, error) {
	if debugToken {
		fmt.Printf("\tOPEN\n")
	}
	if tds.Status() != rdb.StatusDisconnected {
		return nil, connectionOpenError
	}
	var err error

	tds.allHeaders, tds.allHeaderNumberOffset = getHeaderTemplate()

	encrypt := encryptOn
	if config.InsecureDisableEncryption {
		encrypt = encryptNotSupported
	}
	if config.Secure {
		encrypt = encryptRequired
	}

	err = tds.pw.PreLogin(ctx, config.Instance, encrypt)
	if err != nil {
		return nil, err
	}

	sc, err := tds.pr.Prelogin(ctx)
	if err != nil {
		return nil, err
	}

	switch sc.Encryption {
	default:
		if config.Secure {
			return nil, fmt.Errorf("encryption required but server does not support encryption")
		}
	case encryptOn, encryptRequired:
		tlsConfig := &tls.Config{
			DynamicRecordSizingDisabled: true,
			InsecureSkipVerify:          config.InsecureSkipVerify,
			ServerName:                  config.Hostname,
			MinVersion:                  tls.VersionTLS12,
			RootCAs:                     config.RootCAs,
		}

		handshakeConn := &tlsHandshakeConn{
			ctx:  ctx,
			conn: tds,
		}
		connSwitch := &passthroughConn{c: handshakeConn}
		tlsConn := tls.Client(connSwitch, tlsConfig)
		err = tlsConn.Handshake()
		if err != nil {
			return nil, fmt.Errorf("TLS Handshake error: %w", err)
		}

		connSwitch.c = tds.wc
		tds.setTransport(tlsConn)
		tds.Encrypted = true
	}

	// Write LOGIN7 message.
	err = tds.pw.Login(ctx, config)
	if err != nil {
		return nil, err
	}

	si, err := tds.pr.LoginAck(ctx)
	if err != nil {
		return nil, err
	}
	tds.setPacketSize(si.PacketSize)
	tds.ProductVersion = &semver.Version{
		Major:   uint16(si.MajorVersion),
		Minor:   uint16(si.MinorVersion),
		Patch:   si.BuildNumber,
		Product: si.ProgramName,
	}
	tds.ProtocolVersion = &semver.Version{
		Major:   uint16(si.TdsVersion[3]),
		Minor:   uint16(si.TdsVersion[0]),
		Patch:   uint16(si.TdsVersion[1]),
		Product: "TDS",
		InHex:   true,
	}

	err = tds.setupColumnEncryption(si)
	if err != nil {
		return nil, err
	}
	tds.setupUTF8(si)

	tds.syncClose.Lock()
	tds.status = rdb.StatusReady
	tds.syncClose.Unlock()

	return si, tds.NextQuery(ctx)
}

// OpenTDS8 opens a connection using TDS 8.0 protocol.
// TDS 8.0 establishes TLS before any TDS messages, using ALPN for protocol negotiation.
func (tds *Connection) OpenTDS8(ctx context.Context, config *rdb.Config) (*ServerInfo, error) {
	if debugToken {
		fmt.Printf("\tOPEN TDS8\n")
	}
	if tds.Status() != rdb.StatusDisconnected {
		return nil, connectionOpenError
	}

	tds.allHeaders, tds.allHeaderNumberOffset = getHeaderTemplate()

	// TDS 8.0: Establish TLS immediately with ALPN "tds/8.0".
	tlsConfig := &tls.Config{
		NextProtos:         []string{"tds/8.0"},
		InsecureSkipVerify: config.InsecureSkipVerify,
		ServerName:         config.Hostname,
		MinVersion:         tls.VersionTLS12,
		RootCAs:            config.RootCAs,
	}

	tlsConn := tls.Client(tds.wc, tlsConfig)
	err := tlsConn.HandshakeContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("TDS8 TLS handshake error: %w", err)
	}

	// Verify ALPN was negotiated (optional, server may not send it back).
	state := tlsConn.ConnectionState()
	if state.NegotiatedProtocol != "" && state.NegotiatedProtocol != "tds/8.0" {
		return nil, fmt.Errorf("TDS8 ALPN mismatch: got %q, want %q", state.NegotiatedProtocol, "tds/8.0")
	}

	// Switch to TLS connection for all further communication.
	tds.setTransport(tlsConn)
	tds.Encrypted = true

	// TDS 8.0: PRELOGIN is sent over TLS (encryption already established).
	// The encryption field in PRELOGIN is informational only.
	err = tds.pw.PreLogin(ctx, config.Instance, encryptOn)
	if err != nil {
		return nil, err
	}

	_, err = tds.pr.Prelogin(ctx)
	if err != nil {
		return nil, err
	}

	// Write LOGIN7 message.
	err = tds.pw.Login(ctx, config)
	if err != nil {
		return nil, err
	}

	si, err := tds.pr.LoginAck(ctx)
	if err != nil {
		return nil, err
	}
	tds.setPacketSize(si.PacketSize)
	tds.ProductVersion = &semver.Version{
		Major:   uint16(si.MajorVersion),
		Minor:   uint16(si.MinorVersion),
		Patch:   si.BuildNumber,
		Product: si.ProgramName,
	}
	tds.ProtocolVersion = &semver.Version{
		Major:   uint16(si.TdsVersion[3]),
		Minor:   uint16(si.TdsVersion[0]),
		Patch:   uint16(si.TdsVersion[1]),
		Product: "TDS",
		InHex:   true,
	}

	err = tds.setupColumnEncryption(si)
	if err != nil {
		return nil, err
	}
	tds.setupUTF8(si)

	tds.syncClose.Lock()
	tds.status = rdb.StatusReady
	tds.syncClose.Unlock()

	return si, tds.NextQuery(ctx)
}

// this connection is used during TLS Handshake
// TDS protocol requires TLS handshake messages to be sent inside TDS packets
type tlsHandshakeConn struct {
	ctx           context.Context
	conn          *Connection
	mr            *MessageReader
	readBuffer    []byte
	packetPending bool
	continueRead  bool
}

func (c *tlsHandshakeConn) Read(b []byte) (n int, err error) {
	if c.packetPending {
		c.packetPending = false
		_, err = c.conn.pw.writeClose(c.ctx, []byte{}, true)
		if err != nil {
			return 0, fmt.Errorf("cannot send handshake packet: %s", err.Error())
		}
		c.continueRead = false
	}
	if !c.continueRead || len(c.readBuffer) == 0 {
		if c.mr == nil {
			c.mr = c.conn.pr.BeginMessage(c.ctx, packetPreLogin)
		}
		c.readBuffer, err = c.mr.Next(c.ctx)
		if err == io.EOF && n > 0 {
			err = nil
		}
		c.continueRead = true
	}
	n = copy(b, c.readBuffer)
	c.readBuffer = c.readBuffer[n:]
	return n, err
}

func (c *tlsHandshakeConn) Write(b []byte) (n int, err error) {
	if !c.packetPending {
		err = c.conn.pw.BeginMessage(c.ctx, packetPreLogin, false)
		if err != nil {
			return 0, err
		}
		c.packetPending = true
	}
	_, err = c.conn.pw.Write(c.ctx, b)
	return len(b), err
}

func (c *tlsHandshakeConn) Close() error {
	return c.conn.wc.Close()
}

func (c *tlsHandshakeConn) LocalAddr() net.Addr {
	return nil
}

func (c *tlsHandshakeConn) RemoteAddr() net.Addr {
	return nil
}

func (c *tlsHandshakeConn) SetDeadline(_ time.Time) error {
	return nil
}

func (c *tlsHandshakeConn) SetReadDeadline(_ time.Time) error {
	return nil
}

func (c *tlsHandshakeConn) SetWriteDeadline(_ time.Time) error {
	return nil
}

type passthroughConn struct {
	c net.Conn
}

func (c passthroughConn) Read(b []byte) (n int, err error) {
	return c.c.Read(b)
}

func (c passthroughConn) Write(b []byte) (n int, err error) {
	return c.c.Write(b)
}

func (c passthroughConn) Close() error {
	return c.c.Close()
}

func (c passthroughConn) LocalAddr() net.Addr {
	return c.c.LocalAddr()
}

func (c passthroughConn) RemoteAddr() net.Addr {
	return c.c.RemoteAddr()
}

func (c passthroughConn) SetDeadline(t time.Time) error {
	return c.c.SetDeadline(t)
}

func (c passthroughConn) SetReadDeadline(t time.Time) error {
	return c.c.SetReadDeadline(t)
}

func (c passthroughConn) SetWriteDeadline(t time.Time) error {
	return c.c.SetWriteDeadline(t)
}

func (tds *Connection) Reset(c *rdb.Config) error {
	tds.resetNext = true
	sql := c.ResetQuery
	// RESETCONNECTION keeps the isolation level, so a level a transaction
	// began with would carry over to the next user. Restore the server
	// default ahead of ResetQuery, which may set its own.
	if tds.levelSet {
		sql = "set transaction isolation level read committed;" + sql
	}
	if len(sql) == 0 {
		return nil
	}
	ctx := context.Background()
	if c.ResetConnectionTimeout > 0 {
		var cancel func()
		ctx, cancel = context.WithTimeout(ctx, c.ResetConnectionTimeout)
		defer cancel()
	}
	err := tds.Query(ctx, &rdb.Command{SQL: sql}, nil, nil, nil)
	if err == nil {
		tds.levelSet = false
	}
	return err
}

func (tds *Connection) ConnectionInfo() *rdb.ConnectionInfo {
	return &rdb.ConnectionInfo{
		Server:   tds.ProductVersion,
		Protocol: tds.ProtocolVersion,
	}
}

func (tds *Connection) Opened() time.Time {
	return tds.opened
}

func (tds *Connection) Close() {
	tds.syncClose.Lock()
	if tds.status == rdb.StatusDisconnected {
		tds.syncClose.Unlock()
		return
	}
	tds.val = nil
	tds.mr = nil
	tds.status = rdb.StatusDisconnected
	close(tds.onClose)
	tds.syncClose.Unlock()

	tds.done()
	tds.wc.Close()
}

func (tds *Connection) Status() rdb.DriverConnStatus {
	tds.syncClose.Lock()
	status := tds.status
	tds.syncClose.Unlock()
	return status
}

func (tds *Connection) Prepare(*rdb.Command) (preparedStatementToken interface{}, err error) {
	return nil, rdb.ErrNotImplemented
}
func (tds *Connection) Unprepare(preparedStatementToken interface{}) (err error) {
	return rdb.ErrNotImplemented
}

/*
0 = TM_GET_DTC_ADDRESS. Returns DTC network address as a result set with a single-column, single-row binary value.
1 = TM_PROPAGATE_XACT. Imports DTC transaction into the server and returns a local transaction descriptor as a varbinary result set.
5 = TM_BEGIN_XACT. Begins a transaction and returns the descriptor in an ENVCHANGE type 8.
6 = TM_PROMOTE_XACT. Converts an active local transaction into a distributed transaction and returns an opaque buffer in an ENVCHANGE type 15.
7 = TM_COMMIT_XACT. Commits a transaction. Depending on the payload of the request, it can additionally request that another local transaction be started.
8 = TM_ROLLBACK_XACT. Rolls back a transaction. Depending on the payload of the request, it can indicate that after the rollback, a local transaction is to be started.
9 = TM_SAVE_XACT. Sets a savepoint within the active transaction. This request MUST specify a nonempty name for the savepoint.
The request types 5 - 9 were introduced in TDS 7.2.
*/
const (
	tranBegin     = 5
	tranCommit    = 7
	tranRollback  = 8
	tranSavepoint = 9
)

const (
	levelDefault         = 0x00
	levelReadUncommitted = 0x01
	levelReadCommited    = 0x02
	levelRepeatableRead  = 0x03
	levelSerializable    = 0x04
	levelSnapshot        = 0x05
)

func (tds *Connection) transaction(ctx context.Context, tran uint16, label string, iso rdb.IsolationLevel) error {
	tds.syncClose.Lock()
	if tds.status == rdb.StatusDisconnected {
		tds.syncClose.Unlock()
		return connectionNotOpenError
	}
	if tds.status != rdb.StatusReady {
		tds.syncClose.Unlock()
		return connectionInUseError
	}
	tds.status = rdb.StatusQuery
	tds.syncClose.Unlock()

	if tds.mr != nil && !tds.mr.packetEOM {
		panic("Connection not ready to be re-used yet for transaction.")
	}
	// The request gets its own valuer: the last query's would report that
	// query's errors again.
	tds.val = &tranValuer{}

	if err := tds.readAttentionAck(ctx); err != nil {
		return err
	}

	// A pending reset must go out with BEGIN. Left for the first query in
	// the transaction, it would reset the connection and so roll back the
	// transaction just begun.
	reset := tran == tranBegin && tds.resetNext

	tds.mr = tds.pr.BeginMessage(ctx, packetTabularResult)
	err := tds.pw.BeginMessage(ctx, packetTransaction, reset)
	if err != nil {
		return err
	}
	if reset {
		tds.resetNext = false
	}

	var level byte
	switch iso {
	case rdb.LevelDefault:
		level = levelDefault
	case rdb.LevelReadUncommitted:
		level = levelReadUncommitted
	case rdb.LevelReadCommitted:
		level = levelReadCommited
	case rdb.LevelRepeatableRead:
		level = levelRepeatableRead
	case rdb.LevelSerializable:
		level = levelSerializable
	case rdb.LevelSnapshot:
		level = levelSnapshot
	}
	if tran == tranBegin && level != levelDefault {
		tds.levelSet = true
	}

	if len(label) > 254 {
		label = label[:254]
	}
	labelLen := byte(len(label))
	tds.pw.WriteBuffer(tds.getAllHeaders())
	tds.pw.WriteUint16(tran)
	switch tran {
	case tranBegin:
		tds.pw.WriteByte(level)
		tds.pw.WriteByte(labelLen)
		if labelLen != 0 {
			_, err = tds.pw.Write(ctx, []byte(label))
		}
	case tranCommit:
		tds.pw.WriteByte(labelLen)
		if labelLen != 0 {
			_, err = tds.pw.Write(ctx, []byte(label))
		}
		tds.pw.WriteByte(0) // Don't start another transaction.
	case tranRollback:
		tds.pw.WriteByte(labelLen)
		if labelLen != 0 {
			_, err = tds.pw.Write(ctx, []byte(label))
		}
		tds.pw.WriteByte(0) // Don't start another transaction.
	case tranSavepoint:
		tds.pw.WriteByte(labelLen)
		if labelLen != 0 {
			_, err = tds.pw.Write(ctx, []byte(label))
		}
	default:
		panic("Unknown transaction request.")
	}
	if err != nil {
		return err
	}

	err = tds.pw.EndMessage(ctx)
	if err != nil {
		return err
	}
	err = tds.NextQuery(ctx)
	if tran == tranBegin {
		tds.tranEnd = 0
	}
	return tds.tranResult(tran, label, err)
}

// Server errors for a transaction request that finds no transaction open.
const (
	errNoTransactionToCommit   = 3902 // The COMMIT TRANSACTION request has no corresponding BEGIN TRANSACTION.
	errNoTransactionToRollback = 3903 // The ROLLBACK TRANSACTION request has no corresponding BEGIN TRANSACTION.
)

// tranResult is what a transaction request reports for err, the server's
// answer. The server may end a transaction before the request does: by a
// commit or rollback in a batch, or by rolling back after an error. A
// rollback then has nothing left to do. A commit has nothing left to save,
// and reports how the transaction ended: nil if it was committed.
func (tds *Connection) tranResult(tran uint16, label string, err error) error {
	var list rdb.Errors
	if !errors.As(err, &list) || len(list) != 1 {
		return err
	}
	switch {
	case tran == tranRollback && label == "" && list[0].Number == errNoTransactionToRollback:
		return nil
	case tran == tranCommit && list[0].Number == errNoTransactionToCommit:
		switch tds.tranEnd {
		case envCommitTran:
			return nil
		case envRollbackTran:
			return fmt.Errorf("%w: %w", rdb.ErrRolledBack, err)
		}
	}
	return err
}

func (tds *Connection) Begin(ctx context.Context, iso rdb.IsolationLevel) error {
	return tds.transaction(ctx, tranBegin, "", iso)
}
func (tds *Connection) Rollback(savepoint string) error {
	ctx, cancel := context.WithTimeout(context.Background(), tds.rollbackTimeout)
	defer cancel()

	return tds.transaction(ctx, tranRollback, savepoint, rdb.LevelDefault)
}
func (tds *Connection) Commit(ctx context.Context) error {
	return tds.transaction(ctx, tranCommit, "", rdb.LevelDefault)
}
func (tds *Connection) SavePoint(ctx context.Context, name string) error {
	return tds.transaction(ctx, tranSavepoint, name, rdb.LevelDefault)
}

type noopValuer struct {
}

// tranValuer keeps the errors the server answers a transaction request with.
type tranValuer struct {
	noopValuer
	errs rdb.Errors
}

func (v *tranValuer) Message(m *rdb.Message) {
	if m.Type == rdb.SqlError {
		v.errs = append(v.errs, m)
	}
}

func (v *tranValuer) Done() error {
	if len(v.errs) != 0 {
		return v.errs
	}
	return nil
}

func (noopValuer) Columns([]*rdb.Column) error { return nil }
func (noopValuer) Done() error                 { return nil }
func (noopValuer) RowScanned()                 {}
func (noopValuer) Message(*rdb.Message)        {}
func (noopValuer) WriteField(c *rdb.Column, value *rdb.DriverValue, assign rdb.Assigner) error {
	return nil
}
func (noopValuer) RowsAffected(count uint64) {}

func (tds *Connection) Query(ctx context.Context, cmd *rdb.Command, params []rdb.Param, preparedToken interface{}, valuer rdb.DriverValuer) error {
	if debugAPI {
		fmt.Printf("API Query\n")
	}
	tds.syncClose.Lock()
	if tds.status != rdb.StatusReady {
		tds.syncClose.Unlock()
		return connectionInUseError
	}
	tds.syncClose.Unlock()

	if valuer == nil {
		valuer = noopValuer{}
	}
	tds.val = valuer

	if tds.mr != nil && !tds.mr.packetEOM {
		return fmt.Errorf("connection not ready to be re-used yet for query")
	}
	if err := tds.readAttentionAck(ctx); err != nil {
		return err
	}

	tds.startCancelWatch(ctx)
top:
	select {
	default:
		// Nothing
	case <-ctx.Done():
		return ctx.Err()
	}

	moreExec, err := tds.execute(ctx, cmd, params)
	if err != nil {
		return err
	}
	tds.syncClose.Lock()
	doNext := tds.status == rdb.StatusQuery && err == nil
	tds.syncClose.Unlock()

	if doNext {
		_, err = tds.nextResult(ctx)
	}

	if moreExec {
		goto top
	}

	return err
}

// startCancelWatch starts the cancel watch for the query about to be sent,
// ending any watch a query left open by returning without done.
func (tds *Connection) startCancelWatch(ctx context.Context) {
	qdone := make(chan struct{})
	tds.cancelMu.Lock()
	if tds.qdone != nil {
		close(tds.qdone)
	}
	tds.qdone = qdone
	tds.cancelMu.Unlock()

	go tds.asyncWaitCancel(ctx, qdone, tds.rollbackTimeout)
}

// endCancelWatch ends the cancel watch of the current query.
func (tds *Connection) endCancelWatch() {
	tds.cancelMu.Lock()
	if tds.qdone != nil {
		close(tds.qdone)
		tds.qdone = nil
	}
	tds.cancelMu.Unlock()
}

// asyncWaitCancel sends an attention if ctx ends before the query does.
//
// qdone is closed, not sent to, so a watcher that is scheduled late still
// sees its query has ended. Left waiting, it would send its attention when
// ctx ended later, on a connection by then running another query, which the
// server would cancel.
func (tds *Connection) asyncWaitCancel(ctx context.Context, qdone <-chan struct{}, cancelTimeout time.Duration) {
	select {
	case <-ctx.Done():
	case <-qdone:
		return
	case <-tds.onClose:
		return
	}

	// ctx may have ended just as the query did, and select picks either.
	// done closes qdone under cancelMu, so the query cannot end between this
	// check and the attention.
	tds.cancelMu.Lock()
	defer tds.cancelMu.Unlock()
	select {
	case <-qdone:
		return
	default:
	}

	// A request still being written is not cancelled by an attention: its
	// writer stops it at its next packet, and a packet whose write waits on
	// the server is cut here.
	if !tds.pw.interrupt(context.Cause(ctx)) {
		return
	}

	cancelContext, stopCancelContext := context.WithTimeout(context.Background(), cancelTimeout)
	defer stopCancelContext()

	// Owed before it is sent: the acknowledgment can be read before the
	// write returns.
	tds.attnOwed.Store(true)
	sent, err := tds.pw.attention(cancelContext)
	if !sent {
		tds.attnOwed.Store(false)
	}
	if err != nil {
		// TODO: Determine a better error path.
		log.Printf("Cancel attention: %v", err)
	}
}

// readAttentionAck reads the acknowledgment of an attention that crossed
// the end of its query. The server sends it after that query's response, as
// a message of its own; unread, the next request would take it for its own
// reply and fail as cancelled.
func (tds *Connection) readAttentionAck(ctx context.Context) error {
	if !tds.attnOwed.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, tds.rollbackTimeout)
	defer cancel()

	for tds.attnOwed.Load() {
		tds.mr = tds.pr.BeginMessage(ctx, packetTabularResult)
		for {
			var res interface{}
			var err error
			withLock(&tds.syncClose, func() {
				res, err = tds.getSingleResponse(ctx, tds.mr, false)
			})
			if err != nil {
				return fmt.Errorf("ms: reading attention acknowledgment: %w", err)
			}
			if _, eom := res.(MsgEom); eom {
				break
			}
		}
		// Mark the message's last packet read, as done does.
		if err := tds.mr.Close(); err != nil {
			return fmt.Errorf("ms: reading attention acknowledgment: %w", err)
		}
	}
	return nil
}

func (tds *Connection) NextResult(ctx context.Context) (more bool, err error) {
	if debugAPI {
		fmt.Printf("API NextResult\n")
	}
	return tds.nextResult(ctx)
}

func (tds *Connection) nextResult(ctx context.Context) (more bool, err error) {
	tds.syncClose.Lock()

	more = (tds.status == rdb.StatusResultDone)
	if debugAPI {
		fmt.Printf("API nextResult more=%t, tds.status=%d\n", more, tds.status)
	}
	if more {
		tds.status = rdb.StatusQuery
		tds.syncClose.Unlock()

		err = tds.scan(ctx)

		tds.syncClose.Lock()
		more = tds.status == rdb.StatusResultDone || tds.status == rdb.StatusQuery
		tds.syncClose.Unlock()
	} else {
		more = tds.status == rdb.StatusResultDone || tds.status == rdb.StatusQuery
		tds.syncClose.Unlock()
	}
	return more, err
}

func (tds *Connection) NextQuery(ctx context.Context) (err error) {
	if debugAPI {
		fmt.Printf("API NextQuery\n")
		defer fmt.Printf("<API NextQuery\n")
	}
	// The rest of the response is read as scan reads it, less the rows: a
	// later statement's errors and row counts go to the valuer, and a cancel
	// is reported.
	cancelled := false
	run := true
	for run {
		var res interface{}
		var err error
		withLock(&tds.syncClose, func() {
			run = tds.status != rdb.StatusReady && tds.status != rdb.StatusDisconnected
			if !run {
				return
			}
			res, err = tds.getSingleResponse(ctx, tds.mr, false)
		})
		if !run {
			break
		}
		if err != nil {
			tds.done()
			return err
		}
		switch v := res.(type) {
		case *rdb.Message:
			tds.val.Message(v)
		case MsgRowCount:
			tds.val.RowsAffected(v.Count)
		case MsgCancel:
			// Sent for a failed statement, after its error. A request this
			// connection cancelled ends with one too, often with the error
			// flag and not the attention flag, whose acknowledgment then
			// comes as a message of its own.
			cancelled = cancelled || v.IsAttention || v.IsError && tds.attnOwed.Load()
		case MsgEom, MsgFinalDone:
			// The valuer's errors outrank a cancel.
			err = tds.done()
			if err == nil && cancelled {
				err = rdb.ErrCancel
			}
			return err
		}
	}
	return nil
}

func (tds *Connection) done() error {
	if tds == nil {
		return nil
	}
	tds.endCancelWatch()

	mrCloseErr := tds.mr.Close()
	tds.params = nil

	tds.syncClose.Lock()
	tds.col = nil
	if tds.status != rdb.StatusDisconnected {
		tds.status = rdb.StatusReady
	}
	tds.syncClose.Unlock()

	var err error
	if tds.val != nil {
		err = tds.val.Done()
		if err == nil {
			err = mrCloseErr
		}
	}
	return err
}

func (tds *Connection) Scan(ctx context.Context) error {
	if debugAPI {
		fmt.Printf("API Scan\n")
	}
	return tds.scan(ctx)
}

func (tds *Connection) scan(ctx context.Context) error {
	if debugAPI {
		fmt.Printf("api scan\n")
		defer fmt.Printf("<api scan\n")
	}
	tds.syncClose.Lock()
	if tds.status == rdb.StatusResultDone {
		tds.syncClose.Unlock()
		return io.EOF
	}
	if tds.status != rdb.StatusQuery {
		tds.syncClose.Unlock()
		return nil
	}
	tds.syncClose.Unlock()

	var lastMessage *rdb.Message
	hasCol := false
	for {
		var res interface{}
		var err error
		withLock(&tds.syncClose, func() {
			res, err = tds.getSingleResponse(ctx, tds.mr, true)
		})
		if err != nil {
			// Protocol/parse errors often leave the stream mid-row. Force a
			// RESETCONNECTION on the next use so the pool does not hand out a
			// desynced connection (which peeks as tdsToken(0)).
			tds.resetNext = true
			tds.done()
			return err
		}
		switch v := res.(type) {
		case MsgEom:
			// END OF (TDS) MESSAGE.
			err = tds.done()
			if hasCol {
				tds.syncClose.Lock()
				if tds.status != rdb.StatusDisconnected {
					tds.status = rdb.StatusResultDone
				}
				tds.syncClose.Unlock()
			}
			return err
		case *rdb.Message:
			lastMessage = v
			tds.val.Message(v)
		case MsgColumn:
			hasCol = true
		case MsgRow:
			// Sent after the row is scanned.
			// Prep values must be cleared after the initial fill.
			// The prior prep values are no longer valid as they are filled
			// during the row scan.
			tds.val.RowScanned()
		case MsgRowCount:
			tds.val.RowsAffected(v.Count)
		case MsgOrder:
		case MsgDone:
		case MsgFinalDone:
			err = tds.done()
			if hasCol {
				tds.syncClose.Lock()
				if tds.status != rdb.StatusDisconnected {
					tds.status = rdb.StatusResultDone
				}
				tds.syncClose.Unlock()
			}
			return err
		case MsgCancel:
			if v.More && !v.IsAttention && !v.IsServerError {
				// A statement failed and the response goes on: its error is
				// in the valuer. Ending the request here would leave the rest
				// of the response unread.
				break
			}
			err = tds.done()

			if hasCol {
				tds.syncClose.Lock()
				if tds.status != rdb.StatusDisconnected {
					tds.status = rdb.StatusResultDone
				}
				tds.syncClose.Unlock()
			}

			if err != nil {
				return err
			}
			// Often attentions come through as an DONE with Error, not Attention bit on.
			if v.IsAttention || v.IsError {
				return rdb.ErrCancel
			}
			if lastMessage != nil {
				return rdb.Errors{lastMessage}
			}
			return fmt.Errorf("unknown server error, check messages")
		}
		if tds.col == nil {
			continue
		}
		var pb byte
		withLock(&tds.syncClose, func() {
			pb, err = tds.mr.PeekByte(ctx)
		})
		if err == io.EOF {
			continue
		}
		peek := tdsToken(pb)
		if debugToken {
			fmt.Printf("\tPEEK: %v\n", peek)
		}
		switch peek {
		default:
			// Desynced stream: force reset before this connection is reused.
			tds.resetNext = true
			return fmt.Errorf("unknown token peek: %v", peek)
		case tokenDone, tokenDoneInProc, tokenDoneProc, tokenEnvChange, tokenError, tokenInfo, tokenLoginAck, tokenOrder, tokenReturnStatus, tokenReturnValue:
			// Nothing.
		case tokenColumnMetaData:
			tds.status = rdb.StatusResultDone
			return nil
		case tokenRow:
			return nil
		case tokenNBCRow:
			return nil
		}
	}
}

func (tds *Connection) execute(ctx context.Context, cmd *rdb.Command, params []rdb.Param) (more bool, err error) {
	tds.syncClose.Lock()

	if tds.status == rdb.StatusDisconnected {
		tds.syncClose.Unlock()
		return false, connectionNotOpenError
	}
	if tds.status != rdb.StatusReady {
		tds.syncClose.Unlock()
		return false, connectionInUseError
	}
	tds.status = rdb.StatusQuery
	tds.syncClose.Unlock()

	if debugToken {
		if cmd.Bulk != nil {
			fmt.Printf("BULK\n")
		} else {
			fmt.Printf("SQL: %q\n", cmd.SQL)
		}
	}

	tds.mr = tds.pr.BeginMessage(ctx, packetTabularResult)

	switch {
	default:
		err = tds.sendSimpleQuery(ctx, cmd.SQL, tds.resetNext)
	case cmd.Bulk != nil:
		bulk := cmd.Bulk
		prefixSQL := cmd.SQL
		if len(prefixSQL) == 0 || len(params) == 0 {
			startSQL, startParams, err := bulk.Start()
			if err != nil {
				return more, err
			}
			if len(prefixSQL) == 0 {
				prefixSQL = startSQL
			}
			if len(params) == 0 {
				params = startParams
			}
		}
		if len(prefixSQL) > 0 {
			err = tds.sendSimpleQuery(ctx, prefixSQL, tds.resetNext)
			if err != nil {
				return more, err
			}
			var resp interface{}
			withLock(&tds.syncClose, func() {
				resp, err = tds.getSingleResponse(ctx, tds.mr, false)
				if _, ok := resp.(MsgFinalDone); ok && !more {
					tds.mr.packetEOM = false
				}
			})
			if err != nil {
				return more, err
			}
		}
		if len(params) == 0 {
			return more, fmt.Errorf("missing params for bulk insert")
		}
		more, err = tds.sendBulk(ctx, cmd.Bulk, cmd.TruncLongText, params, false)
	case len(params) > 0:
		var enc map[string]*paramEnc
		if tds.ae && !isProcName(cmd.SQL) {
			// Ask which parameters meet encrypted columns, then send the query
			// as its own request.
			var decl []byte
			decl, err = tds.paramDecl(params)
			if err != nil {
				return more, err
			}
			enc, err = tds.describeParamEncryption(ctx, cmd.SQL, string(decl), tds.resetNext)
			tds.resetNext = false
			if err != nil {
				return more, err
			}
			tds.mr = tds.pr.BeginMessage(ctx, packetTabularResult)
		}
		err = tds.sendRPC(ctx, cmd.SQL, cmd.TruncLongText, params, tds.resetNext, enc)
	}
	tds.resetNext = false
	if err != nil {
		return more, err
	}

	return more, tds.scan(ctx)
}

const (
	sp_ExecuteSql = 10
	sp_Execute    = 12
)

var rpcHeaderParam = &rdb.Param{
	Type:   rdb.Text,
	Length: 0,
}

func (tds *Connection) sendSimpleQuery(ctx context.Context, sql string, reset bool) error {
	w := tds.pw
	err := w.BeginMessage(ctx, packetSqlBatch, reset)
	if err != nil {
		return err
	}
	w.WriteBuffer(tds.getAllHeaders())

	w.WriteBuffer(w.UCS2FromString(sql))
	return w.EndMessage(ctx)
}

// sendRPC sends sql with params. Parameters named in enc are sent encrypted.
func (tds *Connection) sendRPC(ctx context.Context, sql string, truncValue bool, params []rdb.Param, reset bool, enc map[string]*paramEnc) error {
	// To make a SQL Query with params:
	// * RPC Param 1 = {Name: "", Type: NText, Field: SqlQuery}
	// * RPC Param 2 = {Name: "", Type: NText, Field: "@MySqlParam1 int,@Foo varchar(400)"}
	// * RPC Param 3 = {Name: "@MySqlParam1", Type: Int, Field: value}
	// * RPC Param 4 = {Name: "@Foo", Type: VarChar, Field: value}
	// Simple! Once figured out.

	tds.params = params
	isProc := isProcName(sql)
	withRecomp := false

	var procID uint16 = sp_ExecuteSql

	w := tds.pw
	err := w.BeginMessage(ctx, packetRPC, reset)
	if err != nil {
		return err
	}
	w.WriteBuffer(tds.getAllHeaders())

	var options uint16 = 0
	if withRecomp {
		options = 1
	}

	if !isProc {
		w.WriteUint16(0xffff) // ProcIDSwitch
		w.WriteUint16(procID)
		w.WriteUint16(options) // 16 bits (2 bytes) - Options: fWithRecomp, fNoMetaData, fReuseMetaData, 13FRESERVEDBIT

		paramNames, err := tds.paramDecl(params)
		if err != nil {
			w.cancelMessage()
			return err
		}
		err = encodeParam(ctx, w, truncValue, tds.ProtocolVersion, rpcHeaderParam, []byte(sql), tds.paramCollation)
		if err != nil {
			w.cancelMessage()
			return err
		}
		err = encodeParam(ctx, w, truncValue, tds.ProtocolVersion, rpcHeaderParam, paramNames, tds.paramCollation)
		if err != nil {
			w.cancelMessage()
			return err
		}
	} else {
		w.WriteUint16(uint16(len(sql))) // ProcIDSwitch
		w.WriteBuffer(w.UCS2FromString(sql))
		w.WriteUint16(options)
	}

	// Other parameters.
	for i := range params {
		param := &params[i]
		adjusted := *param
		adjusted.Type = tds.adjustParamType(param.Type)
		if pe := encryptedParam(enc, param); pe != nil {
			err = tds.encodeEncryptedParam(w, &adjusted, param.Value, pe)
		} else {
			err = encodeParam(ctx, w, truncValue, tds.ProtocolVersion, &adjusted, param.Value, tds.paramCollation)
		}
		if err != nil {
			w.cancelMessage()
			return err
		}
	}
	w.WriteByte(byte(tokenDoneInProc))

	return w.EndMessage(ctx)
}

// isProcName reports whether sql names a procedure to call rather than
// being a batch for sp_executesql.
func isProcName(sql string) bool {
	return !strings.ContainsAny(sql, " \t\r\n")
}

// paramDecl declares params for sp_executesql: "@a int,@b nvarchar(20)".
func (tds *Connection) paramDecl(params []rdb.Param) ([]byte, error) {
	paramNames := &bytes.Buffer{}
	for i := range params {
		param := &params[i]
		if i != 0 {
			paramNames.WriteRune(',')
		}
		if len(param.Name) == 0 {
			return nil, fmt.Errorf("missing parameter name at index: %d", i)
		}

		st, found := sqlTypeLookup[tds.adjustParamType(param.Type)]
		if !found {
			return nil, fmt.Errorf("param %q type not found: %d", param.Name, param.Type)
		}
		fmt.Fprintf(paramNames, "@%s %s", param.Name, st.TypeString(param))
	}
	return paramNames.Bytes(), nil
}

func (tds *Connection) sendBulk(ctx context.Context, bulk rdb.Bulk, truncValue bool, params []rdb.Param, reset bool) (more bool, err error) {
	w := tds.pw
	err = w.BeginMessage(ctx, packetBulkLoad, reset)
	if err != nil {
		return false, err
	}
	var complete bool
	defer func() {
		if !complete {
			// Given up part way: the rows written so far are not to be taken
			// for the whole load.
			w.cancelMessage()
		}
	}()

	w.WriteByte(byte(tokenColumnMetaData))
	w.WriteUint16(uint16(len(params)))
	tdsVer := tds.ProtocolVersion
	// Write column metadata.
	meta := make([]paramTypeInfo, len(params))
	for i, p := range params {
		// UserType ULONG
		// Flags
		// TYPE_INFO
		// ColName (B_VARCHAR)

		var userType uint32
		w.WriteUint32(userType)
		flags := colFlags{}
		_, err := w.Write(ctx, colFlagsToSlice(flags))
		if err != nil {
			return false, err
		}

		ti, err := getParamTypeInfo(tdsVer, p.Type)
		if err != nil {
			return false, err
		}
		meta[i] = ti
		err = encodeType(w, ti, &p, tds.paramCollation)
		if err != nil {
			return false, err
		}
		nameU16 := w.UCS2FromString(p.Name)
		l := len(nameU16) / 2
		if l > 0xff {
			return false, fmt.Errorf("parameter name too long %q", p.Name)
		}
		w.WriteByte(byte(l))
		w.WriteBuffer(nameU16)
	}

	var ct int
loop:
	for {
		err = ctx.Err()
		if err != nil {
			return false, err
		}
		err = bulk.Next(ct, params)
		if err != nil {
			switch err {
			default:
				return false, err
			case io.EOF:
				break loop
			case rdb.ErrBulkSkip:
				continue loop
			case rdb.ErrBulkBatchDone:
				more = true
				break loop
			}
		}
		// Write column data.
		ct++
		w.WriteByte(byte(tokenRow))
		for i, p := range params {
			ti := meta[i]
			err = encodeValue(ctx, w, ti, &p, truncValue, p.Value)
			if err != nil {
				return false, err
			}
		}
		// Send the packets the rows so far fill, so the load streams
		// rather than being held in memory whole until its end.
		_, err = w.Write(ctx, nil)
		if err != nil {
			return false, err
		}
	}
	complete = true
	w.WriteByte(byte(tokenDone))
	w.WriteUint16(0x10)       // Status.
	w.WriteUint16(0)          // Current Command.
	w.WriteUint64(uint64(ct)) // Row Count.

	return more, w.EndMessage(ctx)
}

func (tds *Connection) getSingleResponse(ctx context.Context, m *MessageReader, reportRow bool) (response interface{}, err error) {
	if debugToken {
		fmt.Printf("getSingleResponse\n")
		defer func() {
			fmt.Printf("<getSingleResponse MSG %[1]T : %[1]v\n", response)
		}()
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			if re, is := recovered.(recoverError); is {
				err = re.err
				return
			}
			panic(fmt.Errorf("getSingleResponse panic: %v\n%s", recovered, debug.Stack()))
		}
	}()

	var bb []byte
	read := func(n int) []byte {
		var readErr error
		bb, readErr = m.Fetch(ctx, n)
		if len(bb) > 0 {
			return bb
		}
		if readErr != nil {
			panic(recoverError{err: readErr})
		}
		return bb
	}
	tokenBuf, err := m.Fetch(ctx, 1)
	if err != nil {
		if len(tokenBuf) != 1 && err == io.EOF {
			return MsgEom{}, nil
		}
		return nil, err
	}
	token := tdsToken(tokenBuf[0])
	if token == 0 {
		return nil, errors.New("bad token, is zero")
	}

	switch token {
	case tokenInfo:
		fallthrough
	case tokenError:
		tp := rdb.SqlError
		if token == tokenInfo {
			tp = rdb.SqlInfo
		}
		sqlMsg := &rdb.Message{
			Type: tp,
		}
		_ = binary.LittleEndian.Uint16(read(2)) // length
		sqlMsg.Number = int32(binary.LittleEndian.Uint32(read(4)))
		state := read(1)[0]
		class := read(1)[0]

		_, msg := uconv.Decode.Prefix2(read)
		sqlMsg.Message = msg
		_, sqlMsg.ServerName = uconv.Decode.Prefix1(read)
		_, sqlMsg.ProcName = uconv.Decode.Prefix1(read)
		sqlMsg.LineNumber = int32(binary.LittleEndian.Uint32(read(4)))
		sqlMsg.State = state
		sqlMsg.Class = class

		return sqlMsg, nil
	case tokenColumnMetaData:
		var columns []*SQLColumn
		count := int(binary.LittleEndian.Uint16(read(2)))
		noMetaData := count == 0xffff
		if noMetaData {
			count = 0
		}
		// With column encryption taken, a key table precedes the columns.
		var ceks []*cekEntry
		if tds.ae && !noMetaData {
			ceks = tds.readCekTable(read)
		}
		for i := 0; i < count; i++ {
			column := decodeColumnInfo(read)
			if column.info.Table {
				parts := read(1)[0]
				for pi := byte(0); pi < parts; pi++ {
					uconv.Decode.Prefix2(read)
				}
			}
			if tds.ae && column.wireEncrypted {
				column = decodeCryptoMetadata(read, column, ceks)
			}
			_, column.Name = uconv.Decode.Prefix1(read)
			column.Index = i
			if column.enc != nil {
				if err := column.enc.check(column); err != nil {
					panic(recoverError{err})
				}
			}
			columns = append(columns, column)
		}

		tds.col = columns
		cc := make([]*rdb.Column, len(tds.col))
		for i, dsc := range tds.col {
			cc[i] = &dsc.Column
		}
		tds.val.Columns(cc)

		return MsgColumn{}, nil
	case tokenReturnStatus:
		return MsgRpcResult(binary.LittleEndian.Uint32(read(4))), nil
	case tokenDoneProc:
		fallthrough
	case tokenDoneInProc:
		fallthrough
	case tokenDone:
		msg := MsgDone{
			StatusCode: binary.LittleEndian.Uint16(read(2)),
			CurrentCmd: binary.LittleEndian.Uint16(read(2)),
			Rows:       binary.LittleEndian.Uint64(read(8)),
		}
		if msg.StatusCode == 0 {
			return MsgFinalDone{}, nil
		}
		const (
			doneMore        = 0x1
			doneCount       = 0x10
			doneError       = 0x2
			doneAttn        = 0x20
			doneServerError = 0x100
		)
		if attn, serr, err := msg.StatusCode&doneAttn != 0, msg.StatusCode&doneServerError != 0, msg.StatusCode&doneError != 0; attn || serr || err {
			if attn {
				tds.attnOwed.Store(false)
			}
			return MsgCancel{
				IsAttention:   attn,
				IsServerError: serr,
				IsError:       err,
				More:          msg.StatusCode&doneMore != 0,
			}, nil
		}
		if msg.StatusCode&doneCount != 0 {
			return MsgRowCount{Count: msg.Rows}, nil
		}
		return msg, nil
	case tokenRow:
		for _, column := range tds.col {
			tds.decodeFieldValue(read, column, tds.val.WriteField, reportRow)
		}

		return MsgRow{}, nil
	case tokenNBCRow:
		// Copy the null bitmap out of msgBuf immediately. decodeFieldValue may
		// call fill() when a later column spans packets (e.g. nvarchar(max) PLP),
		// which reuses msgBuf and would corrupt a view into the bitmap — that
		// desyncs the row (tdsToken(0), IntN unknown dataLen, mid-row EOF).
		// Prefer the connection-local scratch (0 alloc for ≤128 columns).
		// byteLen is NullBitmapByteCount (⌈columns/8⌉), not a bit count.
		byteLen := (len(tds.col) + 7) / 8
		var nulls []byte
		if byteLen <= len(tds.nbcNullScratch) {
			nulls = tds.nbcNullScratch[:byteLen]
			copy(nulls, read(byteLen))
		} else {
			nulls = append([]byte(nil), read(byteLen)...)
		}
		for i, column := range tds.col {
			if nulls[i/8]&(1<<(uint(i)%8)) != 0 {
				err = tds.val.WriteField(&column.Column, &rdb.DriverValue{
					Null: true,
				}, nil)
				if err != nil {
					panic(recoverError{err: err})
				}
				continue
			}
			tds.decodeFieldValue(read, column, tds.val.WriteField, reportRow)
		}

		return MsgRow{}, nil
	case tokenOrder:
		// Just read the token.
		length := binary.LittleEndian.Uint16(read(2)) / 2
		var order MsgOrder = make([]uint16, length)
		for i := uint16(0); i < length; i++ {
			order[i] = binary.LittleEndian.Uint16(read(2))
		}
		return order, nil
	case tokenEnvChange:
		length := int(binary.LittleEndian.Uint16(read(2)) - 1)
		tokenType := read(1)[0] // Token Type
		switch tokenType {
		case envBeginTran, envCommitTran, envRollbackTran:
			buf := read(length)
			switch buf[0] {
			case 0:
				tds.currentTransaction = 0
			case 8:
				tds.currentTransaction = binary.LittleEndian.Uint64(buf[1:])
			default:
				return nil, fmt.Errorf("unknown length: %d", buf[0])
			}
			if tokenType != envBeginTran && tds.tranEnd == 0 {
				tds.tranEnd = tokenType
			}
		case 15:
			// Type 15 doesn't obey the length.
			return nil, fmt.Errorf("un-handled env-change type: %d", tokenType)
		case 18:
			if debugToken {
				fmt.Printf("\tRESETCONNECTION\n")
			}
			read(length)
		default:
			read(length)
		}
		// Currently ignore all the data.

		return MsgEnvChange{}, nil
	case tokenReturnValue:
		//ParamOrdinal ushort
		//ParamName B_VARCHAR
		//Status BYTE
		//UserType ULONG
		//Flags 2 BYTES
		//TypeInfo TYPE_INFO
		//Value TYPE_VARBYTE

		paramIndex := binary.LittleEndian.Uint16(read(2))
		_, paramName := uconv.Decode.Prefix1(read)
		status := read(1)[0]
		switch status {
		case 0x01:
		// Output param.
		case 0x02:
		// User defined function.
		default:
			panic(recoverError{fmt.Errorf("unknown status value: 0x%X", status)})
		}

		col := decodeColumnInfo(read)
		col.Name = paramName
		col.Index = int(paramIndex)
		if tds.ae && col.wireEncrypted {
			panic(recoverError{fmt.Errorf("output parameter %s is encrypted: encrypted output parameters are not supported", paramName)})
		}

		outValue := rdb.Nullable{}

		wf := func(col *rdb.Column, value *rdb.DriverValue, assign rdb.Assigner) error {
			outValue.Value = value.Value
			outValue.Null = value.Null
			return nil
		}
		tds.decodeFieldValue(read, col, wf, true)

		if len(tds.params) <= col.Index {
			return nil, fmt.Errorf("INDEX OUT OF RANGE (params=%#v, col=%#v)", tds.params, *col)
		}

		err := rdb.AssignValue(&col.Column, outValue, tds.params[col.Index].Value, nil)
		if err != nil {
			return nil, err
		}

		return MsgParamValue{}, nil
	default:
		// Use byte(token): %X on a Stringer hex-encodes String(), not the numeric value.
		return nil, fmt.Errorf("unknown response code: 0x%02X (%s)", byte(token), token)
	}
}

func getHeaderTemplate() ([]byte, int) {
	/*
		type ALL_HEADER struct {
			TotalLength uint32 // Includes length.
			Headers     []struct {
				Length uint32 // Includes length.
				Type   uint16
				Data   []byte
			}
		}
		Transaction Description: {
			Type = 0x0002
			Data = struct {
				TransactionDescriptor   uint64 // =0
				OutstandingRequestCount uint32 // =1
			}
		}

	*/
	length := 4 + (4 + 2 + (4 + 8))
	bb := make([]byte, length)

	at := 0
	binary.LittleEndian.PutUint32(bb[at:], uint32(length))
	at += 4

	binary.LittleEndian.PutUint32(bb[at:], uint32(length)-4)
	at += 4

	binary.LittleEndian.PutUint16(bb[at:], 0x0002)
	at += 2

	tranNumberOffset := at
	binary.LittleEndian.PutUint64(bb[at:], 0)
	at += 8

	binary.LittleEndian.PutUint32(bb[at:], 1)
	at += 4

	return bb, tranNumberOffset
}

func withLock(lk sync.Locker, f func()) {
	lk.Lock()
	defer lk.Unlock() // For panics.

	f()
}
