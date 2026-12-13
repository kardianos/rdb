package ms

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"

	"github.com/kardianos/rdb/internal/uconv"
)

// TestPLPNvarcharChunkSplit reads short nvarchar(max) values cut into two or
// three PLP chunks at every pair of byte offsets. A surrogate pair must come
// back whole and a lone surrogate as U+FFFD wherever the chunks end, and the
// row after it must read as if alone.
func TestPLPNvarcharChunkSplit(t *testing.T) {
	const next = "next"
	list := []struct {
		Name string
		Wire string
		Want string
	}{
		{Name: "pair between letters", Wire: "41003dd800de4200", Want: "A😀B"},
		{Name: "pair at the end", Wire: "41003dd800de", Want: "A😀"},
		{Name: "two pairs", Wire: "3dd800de3dd801de", Want: "😀😁"},
		{Name: "lone high at the end", Wire: "410000d8", Want: "A\uFFFD"},
		{Name: "lone high before a letter", Wire: "00d84100", Want: "\uFFFDA"},
		{Name: "lone high before a pair", Wire: "00d800d800dc", Want: "\uFFFD\U00010000"},
		{Name: "lone low", Wire: "410000dc4200", Want: "A\uFFFDB"},
		{Name: "odd byte at the end dropped", Wire: "410042", Want: "A"},
	}
	nextWire := uconv.Encode.FromString(next)
	for _, tc := range list {
		t.Run(tc.Name, func(t *testing.T) {
			wire, err := hex.DecodeString(tc.Wire)
			if err != nil {
				t.Fatal(err)
			}
			for i := 1; i < len(wire); i++ {
				for j := i; j < len(wire); j++ {
					chunks := [][]byte{wire[:i], wire[i:j], wire[j:]}
					got := readPLPNvarcharRows(t, plpNVarCharStream(chunks, [][]byte{nextWire}))
					if len(got) != 2 || got[0] != tc.Want || got[1] != next {
						t.Errorf("cut at %d and %d: got %q, want %q then %q", i, j, got, tc.Want, next)
					}
				}
			}
		})
	}
}

// readPLPNvarcharRows returns the nvarchar(max) value of each row in stream.
func readPLPNvarcharRows(t *testing.T, stream []byte) []string {
	t.Helper()
	ctx := context.Background()
	pr := NewPacketReader(&deadlineNop{r: bytes.NewReader(stream)})
	mr := pr.BeginMessage(ctx, packetTabularResult)
	defer mr.Close()
	val := &prepValuer{}
	conn := &Connection{pr: pr, mr: mr, val: val}

	var values []string
	for {
		res, err := conn.getSingleResponse(ctx, mr, true)
		if err != nil {
			t.Fatal(err)
		}
		switch res.(type) {
		case MsgRow:
			values = append(values, val.name)
		case MsgEom, MsgFinalDone:
			return values
		}
	}
}
