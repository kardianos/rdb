// Copyright 2014 Daniel Theophanes.
// Use of this source code is governed by a zlib-style
// license that can be found in the LICENSE file.

package ms

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kardianos/rdb"
	"github.com/kardianos/rdb/internal/uconv"
	"github.com/kardianos/rdb/ms/internal/testcert"
)

// wirePacket is a packet as read off the wire.
type wirePacket struct {
	Type   PacketType
	Status MsgStatus
	Length int
	ID     byte
	Data   []byte
}

// splitPackets splits a written stream into its packets.
func splitPackets(t *testing.T, b []byte) []wirePacket {
	t.Helper()
	var out []wirePacket
	for len(b) > 0 {
		if len(b) < packetHeaderSize {
			t.Fatalf("stream ends in a packet header: %d bytes left", len(b))
		}
		length := int(binary.BigEndian.Uint16(b[2:]))
		if length < packetHeaderSize || length > len(b) {
			t.Fatalf("packet %d: length %d, %d bytes left", len(out), length, len(b))
		}
		out = append(out, wirePacket{
			Type:   PacketType(b[0]),
			Status: MsgStatus(b[1]),
			Length: length,
			ID:     b[6],
			Data:   b[packetHeaderSize:length],
		})
		b = b[length:]
	}
	return out
}

// checkMessage checks packets are one message of type pt holding data,
// framed at packetSize.
func checkMessage(t *testing.T, packets []wirePacket, pt PacketType, packetSize int, data []byte) {
	t.Helper()
	var got []byte
	for i, p := range packets {
		last := i == len(packets)-1
		if p.Type != pt {
			t.Errorf("packet %d: type %d, want %d", i, p.Type, pt)
		}
		if eom := p.Status&statusEOM != 0; eom != last {
			t.Errorf("packet %d of %d: EOM %t", i, len(packets), eom)
		}
		if !last && p.Length != packetSize {
			t.Errorf("packet %d: length %d, want the packet size %d", i, p.Length, packetSize)
		}
		if p.ID != byte(i) {
			t.Errorf("packet %d: id %d", i, p.ID)
		}
		got = append(got, p.Data...)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("message holds %d bytes, want %d (equal prefix %d)", len(got), len(data), equalPrefix(got, data))
	}
}

func equalPrefix(a, b []byte) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func testPayload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

// writeMessage writes data as one message of type pt.
func writeMessage(ctx context.Context, pw *PacketWriter, pt PacketType, data []byte) error {
	if err := pw.BeginMessage(ctx, pt, false); err != nil {
		return err
	}
	if _, err := pw.Write(ctx, data); err != nil {
		return err
	}
	return pw.EndMessage(ctx)
}

// testSlowReader writes a message of several packets to a peer that starts
// reading only after the writer has waited longer than any write deadline
// the writer could set, then checks every byte arrived. rdb v1.4.1 gave each
// write 120 ms, retried three times and then dropped the rest of the packet
// with no error; over TLS the first expired deadline broke the connection
// and every later packet was dropped the same way.
func testSlowReader(t *testing.T, client, server net.Conn) {
	const delay = 600 * time.Millisecond
	data := testPayload(5*defaultPacketSize + 123)

	got := make(chan []byte, 1)
	go func() {
		time.Sleep(delay)
		b, _ := io.ReadAll(server)
		got <- b
	}()

	pw := NewPacketWriter(client)
	start := time.Now()
	err := writeMessage(context.Background(), pw, packetBulkLoad, data)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if took := time.Since(start); took < delay {
		t.Fatalf("message written in %v, before the peer read", took)
	}
	client.Close()
	checkMessage(t, splitPackets(t, <-got), packetBulkLoad, defaultPacketSize, data)
}

func TestPacketWriterSlowReader(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	testSlowReader(t, client, server)
}

func TestPacketWriterSlowReaderTLS(t *testing.T) {
	ca, err := testcert.GenerateCA("rdb test CA", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := ca.GenerateServerCert("localhost", []string{"localhost"}, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(sc.CertPEM, sc.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	cp, sp := net.Pipe()
	server := tls.Server(sp, &tls.Config{Certificates: []tls.Certificate{cert}})
	client := tls.Client(cp, &tls.Config{RootCAs: ca.CertPool(), ServerName: "localhost"})
	defer server.Close()
	handshake := make(chan error, 1)
	go func() { handshake <- server.Handshake() }()
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-handshake; err != nil {
		t.Fatal(err)
	}
	testSlowReader(t, client, server)
}

// TestPacketWriterCancelBetweenPackets ends a request's context after one
// of its packets went out. The request is ended by a packet with the IGNORE
// and EOM bits set (MS-TDS 2.2.1.7), the cancel watcher is not to send an
// attention, and the writer stays usable.
func TestPacketWriterCancelBetweenPackets(t *testing.T) {
	client, server := net.Pipe()
	got := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(server)
		got <- b
	}()

	pw := NewPacketWriter(client)
	ctx, cancel := context.WithCancel(context.Background())
	if err := pw.BeginMessage(ctx, packetBulkLoad, false); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Write(ctx, testPayload(defaultPacketSize)); err != nil {
		t.Fatal(err)
	}
	cancel()
	_, err := pw.Write(ctx, testPayload(defaultPacketSize))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("write after cancel: %v, want context.Canceled", err)
	}
	if pw.interrupt(context.Canceled) {
		t.Error("interrupt asks for an attention for a request given up")
	}
	if err := pw.EndMessage(ctx); err == nil {
		t.Error("EndMessage of a request given up returned no error")
	}

	// The writer is sound: the next message goes out.
	next := []byte("next")
	if err := writeMessage(context.Background(), pw, packetSqlBatch, next); err != nil {
		t.Fatalf("message after the cancelled one: %v", err)
	}
	client.Close()

	packets := splitPackets(t, <-got)
	if len(packets) != 3 {
		t.Fatalf("%d packets, want 3: %+v", len(packets), packets)
	}
	first := packets[0]
	if first.Type != packetBulkLoad || first.Status != statusNormal || first.Length != defaultPacketSize || !bytes.Equal(first.Data, testPayload(defaultPacketBody)) {
		t.Errorf("first packet: type %d, status %d, length %d", first.Type, first.Status, first.Length)
	}
	ignore := packets[1]
	if ignore.Type != packetBulkLoad || ignore.Status != statusEOM|statusIgnore || ignore.Length != packetHeaderSize || ignore.ID != 1 {
		t.Errorf("packet ending the request: %+v, want an empty bulk load packet with EOM and IGNORE, id 1", ignore)
	}
	checkMessage(t, packets[2:], packetSqlBatch, defaultPacketSize, next)
}

// TestPacketWriterCancelMessage gives up a request part way, as sendBulk
// does when a row fails: it is ended with IGNORE, never sent as if whole.
func TestPacketWriterCancelMessage(t *testing.T) {
	sink := &bytes.Buffer{}
	pw := NewPacketWriter(&deadlineNop{w: sink})
	ctx := context.Background()
	if err := pw.BeginMessage(ctx, packetBulkLoad, false); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Write(ctx, testPayload(defaultPacketSize+100)); err != nil {
		t.Fatal(err)
	}
	pw.cancelMessage()
	pw.cancelMessage() // No message is open: nothing happens.

	packets := splitPackets(t, sink.Bytes())
	if len(packets) != 2 || packets[0].Status != statusNormal || packets[1].Status != statusEOM|statusIgnore || packets[1].Length != packetHeaderSize {
		t.Fatalf("packets: %+v, want one full packet and an empty one with EOM and IGNORE", packets)
	}
	if pw.interrupt(context.Canceled) {
		t.Error("interrupt asks for an attention for a request given up")
	}
}

// TestPacketWriterCancelBeforeWrite ends a request's context before any of
// its packets went out: nothing is written.
func TestPacketWriterCancelBeforeWrite(t *testing.T) {
	sink := &bytes.Buffer{}
	pw := NewPacketWriter(&deadlineNop{w: sink})
	if err := pw.BeginMessage(context.Background(), packetSqlBatch, true); err != nil {
		t.Fatal(err)
	}
	pw.WriteBuffer([]byte("select 1;"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pw.EndMessage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("EndMessage: %v, want context.Canceled", err)
	}
	if sink.Len() != 0 {
		t.Errorf("%d bytes written for a request cancelled before its first packet", sink.Len())
	}
	if pw.interrupt(context.Canceled) {
		t.Error("interrupt asks for an attention for a request never sent")
	}
	if err := writeMessage(context.Background(), pw, packetSqlBatch, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if p := splitPackets(t, sink.Bytes()); len(p) != 1 || p[0].Status != statusEOM {
		t.Errorf("next message: %+v, want one packet with only EOM", p)
	}
}

// TestPacketWriterCutBlockedWrite ends a request's context while a packet's
// write waits on a peer that does not read. The cancel watcher cuts it: the
// write returns the context's error at once, and the writer is broken, as
// the packet went out in part.
func TestPacketWriterCutBlockedWrite(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()

	pw := NewPacketWriter(client)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- writeMessage(ctx, pw, packetBulkLoad, testPayload(3*defaultPacketSize))
	}()

	writing := func() bool {
		pw.mu.Lock()
		defer pw.mu.Unlock()
		return pw.writing
	}
	for start := time.Now(); !writing(); time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the write never started")
		}
	}
	// Longer than v1.4.1's deadlines, to show none is set.
	time.Sleep(500 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("write ended before the cancel: %v", err)
	default:
	}

	cancel()
	if pw.interrupt(context.Cause(ctx)) {
		t.Error("interrupt asks for an attention while a packet is being written")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("write: %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked write was not cut")
	}
	if err := pw.BeginMessage(context.Background(), packetSqlBatch, false); err == nil {
		t.Error("BeginMessage on a writer with a packet cut short returned no error")
	}
	if pw.interrupt(context.Canceled) {
		t.Error("interrupt asks for an attention on a broken writer")
	}
}

// TestPacketWriterAttention cancels a request written whole with an
// attention.
func TestPacketWriterAttention(t *testing.T) {
	sink := &bytes.Buffer{}
	pw := NewPacketWriter(&deadlineNop{w: sink})
	ctx := context.Background()
	if err := writeMessage(ctx, pw, packetSqlBatch, []byte("waitfor delay '00:01';")); err != nil {
		t.Fatal(err)
	}
	if !pw.interrupt(context.Canceled) {
		t.Fatal("interrupt asks for no attention for a request written whole")
	}
	sent, err := pw.attention(ctx)
	if !sent || err != nil {
		t.Fatalf("attention: sent %t, %v", sent, err)
	}
	packets := splitPackets(t, sink.Bytes())
	attn := packets[len(packets)-1]
	if len(packets) != 2 || attn.Type != packetAttention || attn.Status != statusEOM || attn.Length != packetHeaderSize {
		t.Errorf("packets: %+v, want the request and an attention", packets)
	}
}

// TestPacketWriterPacketSize frames a message at a negotiated packet size:
// every packet but the last is the packet size (MS-TDS 2.2.3.1.3).
func TestPacketWriterPacketSize(t *testing.T) {
	for _, size := range []int{minPacketSize, 8000, 32576, maxPacketSize} {
		sink := &bytes.Buffer{}
		pw := NewPacketWriter(&deadlineNop{w: sink})
		pw.setPacketSize(size)
		data := testPayload(3*size + 17)
		if err := writeMessage(context.Background(), pw, packetBulkLoad, data); err != nil {
			t.Fatal(err)
		}
		packets := splitPackets(t, sink.Bytes())
		if len(packets) != 4 {
			t.Errorf("size %d: %d packets, want 4", size, len(packets))
		}
		checkMessage(t, packets, packetBulkLoad, size, data)
	}
}

// TestPacketReaderPacketSize reads packets up to the negotiated size, and
// fails a packet longer than it or shorter than its header with an error
// rather than a panic.
func TestPacketReaderPacketSize(t *testing.T) {
	read := func(size int, packet []byte) ([]byte, error) {
		pr := NewPacketReader(&deadlineNop{r: bytes.NewReader(packet)})
		if size != 0 {
			pr.setPacketSize(size)
		}
		return pr.BeginMessage(context.Background(), packetTabularResult).Next(context.Background())
	}

	body := testPayload(32576 - packetHeaderSize)
	packet := buildTDSPacket(packetTabularResult, body)
	if _, err := read(0, packet); err == nil || !strings.Contains(err.Error(), "packet length") {
		t.Errorf("packet of 32576 at the default size: %v, want a packet length error", err)
	}
	got, err := read(32576, packet)
	if err != io.EOF || !bytes.Equal(got, body) {
		t.Errorf("packet of 32576 at that size: %d bytes, %v", len(got), err)
	}
	got, err = read(0, buildTDSPacket(packetTabularResult, body[:defaultPacketBody]))
	if err != io.EOF || len(got) != defaultPacketBody {
		t.Errorf("packet of the default size: %d bytes, %v", len(got), err)
	}

	short := buildTDSPacket(packetTabularResult, nil)
	binary.BigEndian.PutUint16(short[2:], 4)
	if _, err := read(0, short); err == nil {
		t.Error("packet of length 4: no error")
	}
}

// loginResponse is a login response: a LOGINACK, as SQL Server 2025 sends
// it, an ENVCHANGE of the packet size from 4096 to granted, and a DONE.
func loginResponse(t *testing.T, granted string) []byte {
	t.Helper()
	loginAck, err := hex.DecodeString("ad36000174000004164d006900630072006f0073006f00660074002000530051004c0020005300650072007600650072000000000011001397")
	if err != nil {
		t.Fatal(err)
	}
	bVarChar := func(s string) []byte {
		u := uconv.Encode.FromString(s)
		return append([]byte{byte(len(u) / 2)}, u...)
	}
	env := append([]byte{envPacketSize}, bVarChar(granted)...)
	env = append(env, bVarChar("4096")...)
	b := append(loginAck, byte(tokenEnvChange), byte(len(env)), byte(len(env)>>8))
	b = append(b, env...)
	b = append(b, byte(tokenDone))
	return append(b, make([]byte, 12)...)
}

func TestLoginAckPacketSize(t *testing.T) {
	ack := func(granted string) (*ServerInfo, error) {
		packet := buildTDSPacket(packetTabularResult, loginResponse(t, granted))
		return NewPacketReader(&deadlineNop{r: bytes.NewReader(packet)}).LoginAck(context.Background())
	}
	si, err := ack("32576")
	if err != nil {
		t.Fatal(err)
	}
	if si.PacketSize != 32576 || si.ProgramName != "Microsoft SQL Server" {
		t.Errorf("packet size %d, program %q", si.PacketSize, si.ProgramName)
	}
	for _, bad := range []string{"", "abc", "511", "32768"} {
		if _, err := ack(bad); err == nil {
			t.Errorf("granted %q: no error", bad)
		}
	}
}

func TestAskPacketSize(t *testing.T) {
	for _, c := range []struct {
		config, ask int
		ok          bool
	}{
		{0, defaultPacketSize, true},
		{512, 512, true},
		{32767, 32767, true},
		{511, 0, false},
		{32768, 0, false},
		{-1, 0, false},
	} {
		ask, err := askPacketSize(&rdb.Config{PacketSize: c.config})
		if ask != c.ask || (err == nil) != c.ok {
			t.Errorf("PacketSize %d: asks %d, %v", c.config, ask, err)
		}
	}
}

// TestPacketSizeNegotiated logs in asking for each packet size, and checks
// the connection frames and reads at the size the server granted: the
// server's own figure for the session, and a value of many packets sent and
// read back. The server closes a connection whose packets are not framed at
// the granted size.
func TestPacketSizeNegotiated(t *testing.T) {
	checkSkip(t)
	ctx := context.Background()
	text := strings.Repeat("packet size ", 20_000)

	for _, ask := range []int{0, minPacketSize, 8192, maxPacketSize} {
		t.Run(strconv.Itoa(ask), func(t *testing.T) {
			c := *config
			c.PacketSize = ask
			dc, err := (&Driver{}).Open(ctx, &c)
			if err != nil {
				t.Fatal(err)
			}
			granted := dc.(*Connection).PacketSize
			dc.Close()
			if granted < minPacketSize || granted > max(ask, defaultPacketSize) {
				t.Fatalf("asked %d, granted %d", ask, granted)
			}

			pool, err := rdb.Open(&c)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			res, err := pool.Query(ctx, &rdb.Command{
				SQL: `
set textsize 2147483647;
select
	size = (select net_packet_size from sys.dm_exec_connections where session_id = @@spid),
	echo = @text;`,
				Arity: rdb.OneMust,
			}, rdb.Param{Name: "text", Type: rdb.Text, Value: text})
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			var size int
			var echo string
			if err := res.Prep("size", &size).Prep("echo", &echo).Scan(); err != nil {
				t.Fatal(err)
			}
			// Over TLS the server's figure counts its record overhead too.
			if encrypted := dc.(*Connection).Encrypted; size != granted && !(encrypted && size > granted) {
				t.Errorf("asked %d: the driver framed at %d, the server's session at %d", ask, granted, size)
			}
			if echo != text {
				t.Errorf("asked %d: value of %d bytes read back as %d", ask, len(text), len(echo))
			}
			t.Logf("asked %d, granted %d, the server's session at %d", ask, granted, size)
		})
	}
}
