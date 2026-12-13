package ms

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kardianos/rdb"
	"github.com/kardianos/rdb/internal/uconv"
	"github.com/kardianos/rdb/semver"
)

// TestNVarCharReaderParamSplitCharacter sends an nvarchar(max) parameter
// from an io.Reader whose reads cut UTF-8 characters apart. The UTF-16 sent
// must match the whole text encoded at once.
func TestNVarCharReaderParamSplitCharacter(t *testing.T) {
	list := []struct {
		Name   string
		Text   string
		Reader func(io.Reader) io.Reader
	}{
		{Name: "pair across the 4000-byte read", Text: strings.Repeat("a", 3999) + "😀b"},
		{Name: "one byte per read", Text: "aé中😀b", Reader: iotest.OneByteReader},
		{Name: "cut character at the end", Text: "a\xf0\x9f\x98", Reader: iotest.OneByteReader},
		{Name: "lone continuation bytes", Text: "a\x98\x80b", Reader: iotest.OneByteReader},
	}
	ctx := context.Background()
	ver := &semver.Version{Major: 7, Minor: 4, Product: "TDS", InHex: true}
	ti, err := getParamTypeInfo(ver, rdb.TypeVarChar)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range list {
		t.Run(tc.Name, func(t *testing.T) {
			var reader io.Reader = strings.NewReader(tc.Text)
			if tc.Reader != nil {
				reader = tc.Reader(reader)
			}
			param := &rdb.Param{Name: "p", Type: rdb.TypeVarChar, Value: reader}
			sink := &bytes.Buffer{}
			w := NewPacketWriter(&deadlineNop{w: sink})
			if err := w.BeginMessage(ctx, packetRPC, false); err != nil {
				t.Fatal(err)
			}
			if err := encodeValue(ctx, w, ti, param, false, param.Value); err != nil {
				t.Fatal(err)
			}
			if err := w.EndMessage(ctx); err != nil {
				t.Fatal(err)
			}
			got := uconv.Decode.ToString(sentPLPValue(sink.Bytes()))
			want := uconv.Decode.ToString(uconv.Encode.FromString(tc.Text))
			if got != want {
				t.Errorf("sent %d characters with %d U+FFFD, want %d with %d",
					len([]rune(got)), strings.Count(got, "�"), len([]rune(want)), strings.Count(want, "�"))
			}
		})
	}
}

// sentPLPValue joins the PLP chunks of the one value written to packets.
func sentPLPValue(packets []byte) []byte {
	var body []byte
	for len(packets) > 0 {
		n := int(binary.BigEndian.Uint16(packets[2:4]))
		body = append(body, packets[8:n]...)
		packets = packets[n:]
	}
	body = body[8:] // The unknown total length.
	var value []byte
	for {
		n := int(binary.LittleEndian.Uint32(body))
		if n == 0 {
			return value
		}
		value = append(value, body[4:4+n]...)
		body = body[4+n:]
	}
}
