// Copyright 2026 Daniel Theophanes.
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
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kardianos/rdb"
	"github.com/kardianos/rdb/internal/uconv"
	"github.com/kardianos/rdb/semver"
)

// TestPLPChunks moves max-length values both ways in pieces that end anywhere.
// The server may end a PLP chunk of an nvarchar(max) or xml value inside a
// character, even inside a UTF-16 code unit, and may declare a total size it
// does not send. A parameter read from an io.Reader may get a character cut
// across reads, data returned with io.EOF, and reads that return nothing.
// Each value must arrive as if sent whole, and a reader that fails must fail
// the send.
func TestPLPChunks(t *testing.T) {
	list := []struct {
		Name string
		Text string
		// Wire is the UTF-16 the server sends, in hex, for a value no string
		// can make, and Want the text it reads as. Such a value is only read.
		Wire string
		Want string
	}{
		{Name: "empty"},
		{Name: "ascii", Text: "plain"},
		{Name: "two and three byte characters", Text: "é中Жß"},
		{Name: "surrogate pairs", Text: "A😀B😁"},
		{Name: "pair across a 4000-byte read", Text: strings.Repeat("a", 3999) + "😀b"},
		// Larger than the scratch buffer a connection keeps. Read in one
		// chunk, it is one read of many packets.
		{Name: "long", Text: strings.Repeat("Жж😀", 100000)},
		{Name: "cut character at the end", Text: "a\xf0\x9f\x98"},
		{Name: "lone continuation bytes", Text: "a\x98\x80b"},
		{Name: "lone high surrogate", Wire: "410000d8", Want: "A�"},
		{Name: "lone low surrogate", Wire: "410000dc4200", Want: "A�B"},
		{Name: "odd byte at the end", Wire: "410042", Want: "A"},
	}
	for _, tc := range list {
		wire := uconv.Encode.FromString(tc.Text)
		want := uconv.Decode.ToString(wire) // The text sent whole.
		if tc.Wire != "" {
			var err error
			if wire, err = hex.DecodeString(tc.Wire); err != nil {
				t.Fatal(err)
			}
			want = tc.Want
		}
		t.Run(tc.Name+"/read", func(t *testing.T) {
			sizes := []struct {
				Name  string
				Total uint64
			}{
				{Name: "size declared", Total: uint64(len(wire))},
				{Name: "size unknown", Total: textUnknown},
				{Name: "size overstated", Total: 1 << 30},
			}
			for _, column := range []driverType{typeNVarChar, typeXml} {
				for _, chunk := range []int{1, 2, 3, 4047, len(wire)} {
					for _, size := range sizes {
						name := fmt.Sprintf("%s in %d-byte chunks, %s", typeInfoLookup[column].Name, chunk, size.Name)
						got, alloc := readPLPColumn(t, column, size.Total, splitEvery(wire, chunk), uconv.Encode.FromString("next"))
						if len(got) != 2 || got[0] != want || got[1] != "next" {
							t.Errorf("%s: read %s, want %s then %q", name, describe(got), describe([]string{want}), "next")
						}
						// A read costs a few times the value: not a buffer of
						// the declared size, nor one grown anew for each packet.
						if limit := 8*uint64(len(wire)) + 1<<20; alloc > limit {
							t.Errorf("%s: allocated %d bytes, want at most %d", name, alloc, limit)
						}
					}
				}
			}
		})
		if tc.Wire != "" {
			continue
		}
		t.Run(tc.Name+"/send", func(t *testing.T) {
			readers := []struct {
				Name string
				Wrap func(io.Reader) io.Reader
				Err  error // The error the send fails with.
			}{
				{Name: "whole reads", Wrap: func(r io.Reader) io.Reader { return r }},
				{Name: "one byte a read", Wrap: iotest.OneByteReader},
				{Name: "half of each read", Wrap: iotest.HalfReader},
				{Name: "data with EOF", Wrap: iotest.DataErrReader},
				{Name: "empty reads", Wrap: func(r io.Reader) io.Reader { return &emptyReads{r: r} }},
				// As an HTTP request body or a gzip stream cut short fails.
				{Name: "cut short", Wrap: func(r io.Reader) io.Reader { return &failAtEOF{r: r, err: io.ErrUnexpectedEOF} }, Err: io.ErrUnexpectedEOF},
			}
			for _, r := range readers {
				for _, typ := range []rdb.Type{rdb.TypeVarChar, rdb.TypeBinary} {
					name := fmt.Sprintf("%s as %s(max)", r.Name, sqlTypeLookup[typ].SqlName)
					got, err := sendReaderParam(typ, r.Wrap(strings.NewReader(tc.Text)))
					if r.Err != nil {
						if !errors.Is(err, r.Err) {
							t.Errorf("%s: error %v, want %v", name, err, r.Err)
						}
						continue
					}
					if err != nil {
						t.Errorf("%s: %v", name, err)
						continue
					}
					w := tc.Text // Binary goes as is.
					if typ == rdb.TypeVarChar {
						got, w = uconv.Decode.ToString([]byte(got)), want
					}
					if got != w {
						t.Errorf("%s: sent %s, want %s", name, describe([]string{got}), describe([]string{w}))
					}
				}
			}
		})
	}
}

// splitEvery cuts b into chunks of n bytes, the last one shorter.
func splitEvery(b []byte, n int) [][]byte {
	var chunks [][]byte
	for len(b) > 0 {
		c := min(n, len(b))
		chunks = append(chunks, b[:c])
		b = b[c:]
	}
	return chunks
}

// describe names values by length, so a long one does not fill the log.
func describe(values []string) string {
	var b strings.Builder
	for i, v := range values {
		if i > 0 {
			b.WriteString(", ")
		}
		if len(v) <= 40 {
			fmt.Fprintf(&b, "%q", v)
			continue
		}
		fmt.Fprintf(&b, "%d bytes with %d U+FFFD", len(v), strings.Count(v, "�"))
	}
	return "[" + b.String() + "]"
}

// readPLPColumn reads a result set of one max-length column of the given type:
// a row with the value in chunks and the declared total size, then a row with
// next in one chunk. It returns the values and the bytes the read allocated.
func readPLPColumn(t *testing.T, column driverType, total uint64, chunks [][]byte, next []byte) ([]string, uint64) {
	t.Helper()
	var body bytes.Buffer
	body.WriteByte(byte(tokenColumnMetaData))
	binary.Write(&body, binary.LittleEndian, uint16(1))
	binary.Write(&body, binary.LittleEndian, uint32(0)) // User type.
	body.Write([]byte{0x01, 0x00, byte(column)})        // Flags: nullable.
	if column == typeXml {
		body.WriteByte(0) // No schema.
	} else {
		body.Write([]byte{0xff, 0xff})                   // Max length.
		body.Write([]byte{0x09, 0x04, 0xD0, 0x00, 0x34}) // Collation.
	}
	body.WriteByte(0) // No column name.

	for i, value := range [][][]byte{chunks, {next}} {
		body.WriteByte(byte(tokenRow))
		if i == 1 {
			total = uint64(len(next))
		}
		binary.Write(&body, binary.LittleEndian, total)
		for _, chunk := range value {
			binary.Write(&body, binary.LittleEndian, uint32(len(chunk)))
			body.Write(chunk)
		}
		binary.Write(&body, binary.LittleEndian, uint32(0))
	}
	body.WriteByte(byte(tokenDone))
	binary.Write(&body, binary.LittleEndian, uint16(0)) // Final.
	binary.Write(&body, binary.LittleEndian, uint16(0))
	binary.Write(&body, binary.LittleEndian, uint64(2))

	ctx := context.Background()
	stream := buildMultiPacket(packetTabularResult, body.Bytes())
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pr := NewPacketReader(&deadlineNop{r: bytes.NewReader(stream)})
	mr := pr.BeginMessage(ctx, packetTabularResult)
	defer mr.Close()
	val := &plpValuer{}
	conn := &Connection{pr: pr, mr: mr, val: val}
	for {
		res, err := conn.getSingleResponse(ctx, mr, true)
		if err != nil {
			t.Fatal(err)
		}
		switch res.(type) {
		case MsgEom, MsgFinalDone:
			runtime.ReadMemStats(&after)
			// Read the values only now: one that shares a buffer with
			// the next would have changed.
			out := make([]string, len(val.values))
			for i, v := range val.values {
				out[i] = string(v)
			}
			return out, after.TotalAlloc - before.TotalAlloc
		}
	}
}

// plpValuer keeps each value as the driver hands it over.
type plpValuer struct {
	discardValuer
	values [][]byte
}

func (v *plpValuer) WriteField(c *rdb.Column, value *rdb.DriverValue, assign rdb.Assigner) error {
	b, ok := value.Value.([]byte)
	if !ok || value.More || value.Chunked {
		return fmt.Errorf("value %T, more %t, chunked %t: want the whole value as []byte", value.Value, value.More, value.Chunked)
	}
	if value.MustCopy {
		b = bytes.Clone(b)
	}
	v.values = append(v.values, b)
	return nil
}

// sendReaderParam writes a max-length parameter of type typ read from r, and
// returns the bytes it sends.
func sendReaderParam(typ rdb.Type, r io.Reader) (string, error) {
	ctx := context.Background()
	ti, err := getParamTypeInfo(&semver.Version{Major: 7, Minor: 4, Product: "TDS", InHex: true}, typ)
	if err != nil {
		return "", err
	}
	param := &rdb.Param{Name: "p", Type: typ, Value: r}
	sink := &bytes.Buffer{}
	w := NewPacketWriter(&deadlineNop{w: sink})
	if err := w.BeginMessage(ctx, packetRPC, false); err != nil {
		return "", err
	}
	if err := encodeValue(ctx, w, ti, param, false, param.Value); err != nil {
		return "", err
	}
	if err := w.EndMessage(ctx); err != nil {
		return "", err
	}
	var body []byte
	for packets := sink.Bytes(); len(packets) > 0; {
		n := int(binary.BigEndian.Uint16(packets[2:4]))
		body = append(body, packets[packetHeaderSize:n]...)
		packets = packets[n:]
	}
	if total := binary.LittleEndian.Uint64(body); total != textUnknown {
		return "", fmt.Errorf("total size %#x, want unknown", total)
	}
	body = body[8:]
	var value []byte
	for {
		n := int(binary.LittleEndian.Uint32(body))
		body = body[4:]
		if n == 0 {
			break
		}
		value = append(value, body[:n]...)
		body = body[n:]
	}
	// A zero-length chunk sent early would end the value there.
	if len(body) != 0 {
		return "", fmt.Errorf("%d bytes sent after the value ended", len(body))
	}
	return string(value), nil
}

// failAtEOF reads r, then fails with err where r ends.
type failAtEOF struct {
	r   io.Reader
	err error
}

func (f *failAtEOF) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		err = f.err
	}
	return n, err
}

// emptyReads returns nothing, and no error, on every other read.
type emptyReads struct {
	r    io.Reader
	skip bool
}

func (e *emptyReads) Read(p []byte) (int, error) {
	e.skip = !e.skip
	if e.skip {
		return 0, nil
	}
	return e.r.Read(p)
}
