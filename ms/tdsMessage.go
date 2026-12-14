// Copyright 2014 Daniel Theophanes.
// Use of this source code is governed by a zlib-style
// license that can be found in the LICENSE file.

package ms

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/kardianos/rdb/internal/pools/sync2"
	"github.com/kardianos/rdb/internal/sbuffer"
	"github.com/kardianos/rdb/internal/uconv"
)

const (
	// TDS Versions. There are older versions but anything before 7.2 is junk.
	// Many fields were expanded on 7.2 so it is simpler to ignore very old versions.
	version72  = 0x02000972 // SQL Server 2005
	version73A = 0x03000A73 // SQL Server 2008
	version73B = 0x03000B73 // SQL Server 2008 R2
	version74  = 0x04000074 // SQL Server 2012 & SQL Server 2014
)

type PacketType byte

const (
	packetSqlBatch      PacketType = 1
	packetOldLogin      PacketType = 2
	packetRPC           PacketType = 3
	packetTabularResult PacketType = 4 // Server response.
	packetTransaction   PacketType = 0x0E

	packetAttention PacketType = 6
	packetBulkLoad  PacketType = 7

	packetTransactionManagerRequest PacketType = 14

	packetTDS7Login PacketType = 16
	packetSSPI      PacketType = 17
	packetPreLogin  PacketType = 18
)

type MsgStatus byte

// Bit field values.
const (
	statusNormal                  MsgStatus = 0x00
	statusEOM                     MsgStatus = 0x01
	statusIgnore                  MsgStatus = 0x02
	statusResetConnection         MsgStatus = 0x08
	statusResetConnectionSkipTran MsgStatus = 0x10
)

const (
	// defaultPacketSize is the packet size of a connection until its login
	// negotiates another (MS-TDS 2.2.3.1.3), and the size a login asks for
	// when the config names none.
	defaultPacketSize = 4096
	// minPacketSize and maxPacketSize bound a negotiated packet size.
	minPacketSize = 512
	maxPacketSize = 32767

	packetHeaderSize = 8
)

// aLongTimeAgo is a write deadline that has passed: set on a connection, it
// ends the write blocked on it at once.
var aLongTimeAgo = time.Unix(1, 0)

type connWriteDeadline interface {
	io.Writer
	SetWriteDeadline(t time.Time) error
}

// PacketWriter frames messages into packets and writes them to w.
//
// A packet is written whole or not at all. No deadline is set on the write of
// a request's packet: one that expired would leave the packet sent in part
// (and a TLS connection unusable). A write that fails leaves the stream
// mid-packet, so the writer is then broken and every later message fails with
// the error that broke it.
//
// A request's context is checked before each of its packets. When it has
// ended before the last packet, the request is cancelled as MS-TDS 2.2.1.7
// says: one with no packet written is dropped, and one with packets written
// is ended by a packet with the IGNORE and EOM bits set. The connection's
// cancel watcher (interrupt) cuts the packet being written when the context
// ends, as its write waits on a server that is not reading, and sends an
// attention for a request that was written whole.
type PacketWriter struct {
	w          connWriteDeadline
	PacketType PacketType

	buffer *bytes.Buffer

	// Reused packet frame (header + body), the length of a packet.
	frame []byte
	// Scratch for little-endian integer encodes into buffer.
	intScratch [8]byte
	// Reused UTF-16LE encode scratch for SQL text and string params.
	ucs2Scratch []byte

	packetNumber uint8
	resetPacket  bool
	started      bool // A packet of the open message has been written.

	// cancelTimeout bounds the write of a packet sent to cancel a request:
	// the IGNORE packet that ends a request written in part, or an attention.
	cancelTimeout time.Duration

	single *sync2.Semaphore

	// mu orders the cancel watcher, on its own goroutine, against the packet
	// writes of a request. The fields below it are written under mu.
	mu        sync.Mutex
	open      bool  // A message is begun and has not ended.
	abandoned bool  // The last message ended before its last packet.
	writing   bool  // A packet of a request is being written to w.
	cut       bool  // The cancel watcher cut the packet being written.
	err       error // The stream is broken: a packet went out in part.
}

func NewPacketWriter(w connWriteDeadline) *PacketWriter {
	tds := &PacketWriter{
		w:             w,
		cancelTimeout: 30 * time.Second,
		single:        sync2.NewSemaphore(1),
	}
	tds.setPacketSize(defaultPacketSize)
	return tds
}

// setPacketSize frames the messages begun after it in packets of size bytes.
func (tds *PacketWriter) setPacketSize(size int) {
	if len(tds.frame) == size {
		return
	}
	tds.frame = make([]byte, size)
	if tds.buffer == nil {
		tds.buffer = bytes.NewBuffer(make([]byte, 0, size))
		return
	}
	tds.buffer.Grow(size)
}

func (tds *PacketWriter) BeginMessage(ctx context.Context, PacketType PacketType, reset bool) error {
	err := tds.single.Acquire(ctx)
	if err != nil {
		return err
	}
	tds.mu.Lock()
	err = tds.err
	if err == nil {
		tds.open = true
		tds.abandoned = false
	}
	tds.mu.Unlock()
	if err != nil {
		tds.single.Release()
		return err
	}
	tds.buffer.Reset()

	tds.resetPacket = reset
	tds.PacketType = PacketType
	tds.packetNumber = 0
	tds.started = false
	return nil
}

func (tds *PacketWriter) Write(ctx context.Context, bb []byte) (n int, err error) {
	return tds.writeClose(ctx, bb, false)
}

func (tds *PacketWriter) WriteBuffer(v []byte) (n int) {
	n, _ = tds.buffer.Write(v)
	return
}
func (tds *PacketWriter) WriteByte(v byte) (n int) {
	tds.buffer.WriteByte(v)
	return 1
}
func (tds *PacketWriter) WriteUint16(v uint16) (n int) {
	binary.LittleEndian.PutUint16(tds.intScratch[:2], v)
	tds.buffer.Write(tds.intScratch[:2])
	return 2
}
func (tds *PacketWriter) WriteUint32(v uint32) (n int) {
	binary.LittleEndian.PutUint32(tds.intScratch[:4], v)
	tds.buffer.Write(tds.intScratch[:4])
	return 4
}
func (tds *PacketWriter) WriteUint64(v uint64) (n int) {
	binary.LittleEndian.PutUint64(tds.intScratch[:8], v)
	tds.buffer.Write(tds.intScratch[:8])
	return 8
}

// UCS2FromString encodes s as UTF-16LE into a writer-local scratch buffer.
// The returned slice is valid only until the next UCS2* call on this writer.
func (tds *PacketWriter) UCS2FromString(s string) []byte {
	tds.ucs2Scratch = uconv.Encode.AppendString(tds.ucs2Scratch[:0], s)
	return tds.ucs2Scratch
}

// UCS2FromBytes encodes s (UTF-8 bytes) as UTF-16LE into writer-local scratch.
func (tds *PacketWriter) UCS2FromBytes(s []byte) []byte {
	tds.ucs2Scratch = uconv.Encode.AppendBytes(tds.ucs2Scratch[:0], s)
	return tds.ucs2Scratch
}

// UCS2Prefixed encodes prefix+s as UTF-16LE without allocating the concatenated string.
func (tds *PacketWriter) UCS2Prefixed(prefix, s string) []byte {
	tds.ucs2Scratch = uconv.Encode.AppendString(tds.ucs2Scratch[:0], prefix)
	tds.ucs2Scratch = uconv.Encode.AppendString(tds.ucs2Scratch, s)
	return tds.ucs2Scratch
}

func (tds *PacketWriter) EndMessage(ctx context.Context) error {
	_, err := tds.writeClose(ctx, nil, true)
	return err
}

var errNoMessage = errors.New("ms: no message is open on the packet writer")

func (tds *PacketWriter) writeClose(ctx context.Context, bb []byte, closeMessage bool) (int, error) {
	if !tds.open {
		// The message ended already: written whole, or given up on an error
		// that was returned then.
		tds.mu.Lock()
		err := tds.err
		tds.mu.Unlock()
		if err == nil {
			err = errNoMessage
		}
		return 0, err
	}
	bufN, _ := tds.buffer.Write(bb)
	body := len(tds.frame) - packetHeaderSize

	for {
		l := body
		status := statusNormal
		if tds.buffer.Len() <= body {
			if !closeMessage {
				return bufN, nil
			}
			l = tds.buffer.Len()
			status = statusEOM
		}
		stopped, err := tds.writePacket(ctx, status, l)
		if stopped {
			return bufN, tds.abandon(err)
		}
		if err != nil {
			tds.end(true)
			return bufN, err
		}
		if status&statusEOM != 0 {
			tds.end(false)
			return bufN, nil
		}
	}
}

// writePacket frames the next l bytes of the buffer as a packet of the open
// message and writes it whole. It writes nothing when the writer is broken,
// or when ctx has ended, which it reports as stopped.
func (tds *PacketWriter) writePacket(ctx context.Context, status MsgStatus, l int) (stopped bool, err error) {
	// The context is checked under mu: the cancel watcher, which takes mu
	// only once the context has ended, either finds this packet being written
	// or leaves it to be stopped here.
	tds.mu.Lock()
	err = tds.err
	if err == nil {
		if err = ctx.Err(); err != nil {
			stopped = true
		} else {
			tds.writing = true
		}
	}
	tds.mu.Unlock()
	if err != nil {
		return stopped, err
	}

	if tds.resetPacket {
		tds.resetPacket = false
		status |= statusResetConnection
	}
	length := l + packetHeaderSize
	buf := tds.frame[:length]

	// MsgType - uint8
	buf[0] = byte(tds.PacketType)

	// MsgStatus - uint8
	buf[1] = byte(status)

	// Length - uint16, include all headers and entire length.
	binary.BigEndian.PutUint16(buf[2:], uint16(length))

	// SPID - uint16, either send server ID or zero.
	binary.BigEndian.PutUint16(buf[4:], 0)

	// PacketID - uint8, increment each time it is sent, allow overflow. for a given message.
	buf[6] = tds.packetNumber
	tds.packetNumber++

	// Window - uint8, should be zero. Ignored.
	buf[7] = 0

	// PacketData
	copy(buf[packetHeaderSize:], tds.buffer.Next(l))

	if debugProto {
		fmt.Println("Client -> Server")
		fmt.Println(hex.Dump(buf))
	}

	err = writeFull(tds.w, buf)
	tds.started = true

	tds.mu.Lock()
	tds.writing = false
	switch {
	case tds.cut:
		// Cut, the write may yet have ended whole, but the deadline set to
		// cut it ends every later one.
		err = tds.err
	case err != nil:
		tds.err = err
	}
	tds.mu.Unlock()
	return false, err
}

// abandon ends the open request before its last packet, as its context
// ended with err, and returns err. A request with no packet written is
// dropped. One with packets written is ended by a packet with the IGNORE and
// EOM bits set, which the server answers with a DONE that has DONE_ERROR set
// (MS-TDS 2.2.1.7); an attention would not cancel it.
func (tds *PacketWriter) abandon(err error) error {
	tds.buffer.Reset()
	tds.resetPacket = false
	if tds.started {
		werr := tds.writeControl(tds.PacketType, statusEOM|statusIgnore, tds.packetNumber)
		switch {
		case werr == nil:
		case err == nil:
			err = werr
		default:
			err = fmt.Errorf("%w; ending the request written in part: %w", err, werr)
		}
	}
	tds.end(true)
	return err
}

// end ends the open message and releases the writer. abandoned reports that
// the message ended before its last packet was written.
func (tds *PacketWriter) end(abandoned bool) {
	tds.mu.Lock()
	tds.open = false
	tds.abandoned = abandoned
	tds.mu.Unlock()
	tds.single.Release()
}

// cancelMessage gives up the open message, if one is, as abandon does when
// its context ends: no more of it is written. The caller returns the error
// it gives up on.
func (tds *PacketWriter) cancelMessage() {
	if tds.open {
		tds.abandon(nil)
	}
}

// writeControl writes a packet of no data that cancels a request: the IGNORE
// packet that ends one written in part, or an attention. It is written after
// the request's context ended, so its write has a deadline, cancelTimeout; a
// write that fails, the deadline's included, breaks the writer.
func (tds *PacketWriter) writeControl(pt PacketType, status MsgStatus, packetID uint8) error {
	tds.mu.Lock()
	err := tds.err
	tds.mu.Unlock()
	if err != nil {
		return err
	}
	var p [packetHeaderSize]byte
	p[0] = byte(pt)
	p[1] = byte(status)
	binary.BigEndian.PutUint16(p[2:], packetHeaderSize)
	p[6] = packetID

	if debugProto {
		fmt.Println("Client -> Server")
		fmt.Println(hex.Dump(p[:]))
	}
	if tds.cancelTimeout > 0 {
		err = tds.w.SetWriteDeadline(time.Now().Add(tds.cancelTimeout))
	}
	if err == nil {
		err = writeFull(tds.w, p[:])
	}
	if err == nil && tds.cancelTimeout > 0 {
		err = tds.w.SetWriteDeadline(time.Time{})
	}
	if err != nil {
		tds.mu.Lock()
		if tds.err == nil {
			tds.err = err
		}
		err = tds.err
		tds.mu.Unlock()
	}
	return err
}

// interrupt is called by the cancel watcher once the context of the request
// being sent or run has ended, with its cause. It reports whether an
// attention is to cancel the request: one written whole. A packet being
// written is cut, as its write may wait for ever on a server that does not
// read, which leaves the stream mid-packet and breaks the writer. A request
// between packets is left to the writer, which stops it at its next packet.
func (tds *PacketWriter) interrupt(cause error) (attention bool) {
	tds.mu.Lock()
	defer tds.mu.Unlock()
	switch {
	case tds.err != nil:
		return false
	case tds.writing:
		tds.cut = true
		tds.err = fmt.Errorf("ms: request cancelled while one of its packets was being written, the connection is unusable: %w", cause)
		tds.w.SetWriteDeadline(aLongTimeAgo)
		return false
	case tds.open:
		return false
	}
	return !tds.abandoned
}

// attention sends an attention, which cancels the request the server runs,
// once no message is being written. It sends none when the last request was
// given up before its last packet, or the writer is broken. sent reports
// whether it wrote, even in part.
func (tds *PacketWriter) attention(ctx context.Context) (sent bool, err error) {
	err = tds.single.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer tds.single.Release()

	tds.mu.Lock()
	skip := tds.abandoned || tds.err != nil
	tds.mu.Unlock()
	if skip {
		return false, nil
	}
	return true, tds.writeControl(packetAttention, statusEOM, 0)
}

// writeFull writes all of p to w. A Writer returns an error when it writes
// less than all of p (io.Writer); one that writes nothing and returns none is
// taken to have failed.
func writeFull(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

type PacketReader struct {
	buffer sbuffer.Buffer
	// Reusable assembly buffer for MessageReader.fill (connection-scoped).
	msgBuf []byte
	// packetSize is the length of the largest packet read.
	packetSize int
}

func NewPacketReader(r sbuffer.ConnReadDeadline) *PacketReader {
	return &PacketReader{
		buffer:     sbuffer.NewBuffer(r, defaultPacketSize),
		packetSize: defaultPacketSize,
	}
}

// setPacketSize reads packets of up to size bytes from the next one. It is
// called between messages.
func (tds *PacketReader) setPacketSize(size int) {
	tds.packetSize = size
	tds.buffer.Grow(size)
}

func (tds *PacketReader) BeginMessage(_ context.Context, expectType PacketType) *MessageReader {
	return &MessageReader{
		packet:  tds,
		msgType: expectType,
	}
}

type MessageReader struct {
	packet  *PacketReader
	msgType PacketType
	length  int

	// For fetch. current is a window into packet.msgBuf (or empty).
	current   []byte
	packetEOM bool
}

// Read another packet.
func (mr *MessageReader) Next(ctx context.Context) ([]byte, error) {
	buf := mr.packet.buffer
	if mr.length != 0 {
		buf.Used(mr.length)
		mr.length = 0
	}
	var err error
	var debugMessage []byte

	bb, err := buf.Next(ctx, 8)
	if err != nil {
		return nil, err
	}

	if bb[0] != byte(mr.msgType) {
		buf.Used(8)
		if debugProto {
			fmt.Println("Server -> Client (header)")
			debugMessage = append(debugMessage, bb...)
			fmt.Println(hex.Dump(debugMessage))
		}
		return nil, UnexpectedMessage{
			Expected: mr.msgType,
			Received: PacketType(bb[0]),
		}
	}
	// MsgStatus is a bit field (MS-TDS packet header); EOM is 0x01.
	packetEOM := MsgStatus(bb[1])&statusEOM != 0
	if debugProto {
		debugMessage = make([]byte, 8)
		copy(debugMessage, bb)
	}
	length := int(binary.BigEndian.Uint16(bb[2:]))
	buf.Used(8)

	if length < packetHeaderSize || length > mr.packet.packetSize {
		return nil, fmt.Errorf("ms: packet length %d is outside %d to %d", length, packetHeaderSize, mr.packet.packetSize)
	}
	mr.length = length - packetHeaderSize
	bb, err = buf.Next(ctx, mr.length)
	if debugProto {
		fmt.Println("Server -> Client")
		debugMessage = append(debugMessage, bb...)
		fmt.Println(hex.Dump(debugMessage))
	}
	if err != nil {
		return nil, fmt.Errorf("buf.Next: %w", err)
	}
	if packetEOM {
		err = io.EOF
	}
	return bb, err
}
func (mr *MessageReader) Close() error {
	if mr == nil || mr.packet == nil {
		return nil
	}
	buf := mr.packet.buffer
	if mr.length != 0 {
		buf.Used(mr.length)
		mr.length = 0
	}
	return nil
}

func (r *MessageReader) FetchAll(ctx context.Context) (ret []byte, err error) {
	_, err = r.Fetch(ctx, 0)
	if err != nil {
		return ret, err
	}
	return r.Fetch(ctx, r.length)
}

func (r *MessageReader) PeekByte(ctx context.Context) (out byte, err error) {
	if r == nil {
		return 0, io.EOF
	}

	const n = 1
	if len(r.current) >= n {
		return r.current[0], nil
	}
	if r.packetEOM {
		return 0, io.EOF
	}
	for len(r.current) < n {
		err = r.fill(ctx)
		if err != nil {
			return 0, err
		}
	}
	return r.current[0], nil
}

func (r *MessageReader) fill(ctx context.Context) error {
	if r.packetEOM {
		return io.ErrUnexpectedEOF
	}
	next, err := r.Next(ctx)
	if err != nil {
		if err != io.EOF {
			return err
		}
		r.packetEOM = true
	}
	// Copy packet body out of the shared sbuffer into a connection-scoped
	// reusable buffer so later sbuffer reads cannot overwrite unread data.
	remain := r.current
	need := len(remain) + len(next)
	buf := r.packet.msgBuf
	if cap(buf) < need {
		// Grow by a share of the size, so a value read across many packets
		// is not copied again for each one.
		buf = slices.Grow(buf[:0], need)
	}
	// Move the unread bytes to the front, unless they are there already,
	// then append the packet.
	buf = buf[:need]
	if len(remain) > 0 && &buf[0] != &remain[0] {
		copy(buf, remain)
	}
	copy(buf[len(remain):], next)
	r.packet.msgBuf = buf
	r.current = buf
	return nil
}
func (r *MessageReader) Fetch(ctx context.Context, n int) (ret []byte, err error) {
	if r == nil {
		return nil, io.EOF
	}
	if n == 0 {
		return nil, nil
	}
	if len(r.current) >= n {
		ret = r.current[:n:n]
		r.current = r.current[n:]
		return ret, nil
	}
	if r.packetEOM {
		return nil, io.EOF
	}
	for len(r.current) < n {
		err = r.fill(ctx)
		if err != nil {
			return nil, err
		}
	}
	ret = r.current[:n:n]
	r.current = r.current[n:]
	return ret, nil
}
