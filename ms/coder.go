// Copyright 2014 Daniel Theophanes.
// Use of this source code is governed by a zlib-style
// license that can be found in the LICENSE file.

package ms

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kardianos/rdb"
	"github.com/kardianos/rdb/internal/uconv"
	"github.com/kardianos/rdb/semver"
)

var minDateTime = time.Date(1753, time.January, 1, 0, 0, 0, 0, time.UTC)

var zeroDateTime = time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)

func zeroDateN(loc *time.Location) time.Time {
	return time.Date(1, time.January, 1, 0, 0, 0, 0, loc)
}

func encodeType(w *PacketWriter, ti paramTypeInfo, param *rdb.Param, collation [5]byte) error {
	// Start TYPE_INFO.
	// Write the type of field this is.
	w.WriteByte(byte(ti.T))

	switch {
	case ti.Bytes:
		var typeLength uint32
		isMax := ti.IsMaxParam(param)
		if isMax {
			typeLength = 0xFFFF
		} else {
			typeLength = uint32(param.Length)
			if ti.NChar {
				// Double the stated length if utf16 sized text.
				typeLength += typeLength
			}
		}

		// Write type length. This is different then the field length.
		switch ti.Len {
		case 1:
			w.WriteByte(uint8(typeLength))
		case 2:
			w.WriteUint16(uint16(typeLength))
		case 4:
			w.WriteUint32(typeLength)
		}
		if ti.IsText {
			w.WriteBuffer(collation[:])
		}
	case ti.T == typeIntN:
		w.WriteByte(ti.W) // TYPE_INFO width.
	case ti.T == typeBitN:
		w.WriteByte(ti.W) // TYPE_INFO width.
	case ti.IsPrSc:
		typeLength, err := decimalLength(param.Precision)
		if err != nil {
			return err
		}
		w.WriteByte(typeLength) // TYPE_INFO width.
		w.WriteByte(byte(param.Precision))
		w.WriteByte(byte(param.Scale))
	case ti.T == typeFloatN:
		w.WriteByte(ti.W) // TYPE_INFO width.
	case ti.T == typeMoneyN:
		w.WriteByte(ti.W) // TYPE_INFO width (4 for smallmoney, 8 for money).
	case ti.T == typeGuid:
		w.WriteByte(16) // TYPE_INFO width (fixed at 16 bytes for GUID).
	case ti.T == typeXml:
		// XML type uses PLP format with schema info.
		// Schema byte = 0 (no schema).
		w.WriteByte(0)
	case ti.T == typeDateTimeN:
		w.WriteByte(ti.W) // TYPE_INFO width.
	case ti.Dt != 0:
		switch ti.Len {
		case 0:
		case 1:
			w.WriteByte(7) // TYPE_INFO scale.
		}
	}
	return nil
}

const (
	textNULL    = 0xFFFFFFFFFFFFFFFF
	textUnknown = 0xFFFFFFFFFFFFFFFE
)

func encodeValue(ctx context.Context, w *PacketWriter, ti paramTypeInfo, param *rdb.Param, truncValues bool, value interface{}) error {
	var nullValue bool
	if value == rdb.Null || value == nil || param.Null {
		nullValue = true
	}

	switch {
	default:
		return fmt.Errorf("unhandled type for param @%s", param.Name)
	case ti.Bytes:
		// End TYPE_INFO.
		// Start ParamLenData.
		// This uses type info, but lengths refer to the actual field value.

		switch v := value.(type) {
		case *string:
			value = *v
		case *[]byte:
			value = *v
		}
		var typeLength uint32
		var maxLen bool
		if ti.IsMaxParam(param) {
			typeLength = 0xFFFF
			maxLen = true
		} else {
			typeLength = uint32(param.Length)
			if ti.NChar {
				// Double the stated length if utf16 sized text.
				typeLength += typeLength
			}
		}
		if maxLen {
			if nullValue {
				w.WriteUint64(textNULL)
				return nil
			}
			if reader, ok := value.(io.Reader); ok {
				// Size Unknown.
				var bb = make([]byte, 4000)
				w.WriteUint64(textUnknown)
				var err error
				var n int
				// The first held bytes of bb are a UTF-8 character the last Read cut off.
				held := 0
				for {
					n, err = reader.Read(bb[held:])
					if err != nil {
						if err == io.EOF {
							break
						}
						return err
					}

					writeBb := bb[:n]
					if ti.NChar {
						filled := held + n
						held = incompleteUTF8Len(bb[:filled])
						writeBb = w.UCS2FromBytes(bb[:filled-held])
						copy(bb, bb[filled-held:filled])
						if len(writeBb) == 0 {
							// The Read only began a character; a zero-length chunk would end the value.
							continue
						}
					}
					w.WriteUint32(uint32(len(writeBb)))
					// Use w.Write() to write to buffer and attempt to send.
					// This should prevent the internal buffer from getting too big.
					_, err = w.Write(ctx, writeBb)
					if err != nil {
						return fmt.Errorf("failed to write internal buffer: %w", err)
					}
				}
				if held > 0 {
					// The value ended inside a character; its bytes go as U+FFFD.
					writeBb := w.UCS2FromBytes(bb[:held])
					w.WriteUint32(uint32(len(writeBb)))
					if _, err = w.Write(ctx, writeBb); err != nil {
						return fmt.Errorf("failed to write internal buffer: %w", err)
					}
				}
				// Write end of field.
				w.WriteUint32(0)
				return nil
			}
			var writeBb []byte
			switch v := value.(type) {
			case string:
				if ti.NChar {
					writeBb = w.UCS2FromString(v)
				} else {
					writeBb = []byte(v)
				}
			case []byte:
				if ti.NChar {
					writeBb = w.UCS2FromBytes(v)
				} else {
					writeBb = v
				}
			default:
				rv := reflect.ValueOf(v)
				k := rv.Kind()
				switch k {
				default:
					return fmt.Errorf("max unsupported type: %[1]T=%[1]s, kind=%[2]v", value, k)
				case reflect.Int32:
					s := string(rune(rv.Int()))
					if ti.NChar {
						writeBb = w.UCS2FromString(s)
					} else {
						writeBb = []byte(s)
					}
				case reflect.String:
					if ti.NChar {
						writeBb = w.UCS2FromString(rv.String())
					} else {
						writeBb = []byte(rv.String())
					}
				case reflect.Slice:
					if ti.NChar {
						writeBb = w.UCS2FromBytes(rv.Bytes())
					} else {
						writeBb = rv.Bytes()
					}
				}
			}
			if writeBb == nil {
				w.WriteUint64(textNULL)
				return nil
			}
			if len(writeBb) == 0 {
				w.WriteUint64(0)
				w.WriteUint32(0)
				return nil
			}

			w.WriteUint64(textUnknown)
			w.WriteUint32(uint32(len(writeBb)))
			w.WriteBuffer(writeBb)
			w.WriteUint32(0)
			return nil

		}
		if nullValue {
			w.WriteUint16(0xFFFF) // Field length.
			return nil
		}

		// A non-max value.
		var writeBb []byte
		switch {
		case ti.Bytes:
			switch v := value.(type) {
			case string:
				if ti.NChar {
					writeBb = w.UCS2FromString(v)
				} else {
					writeBb = []byte(v)
				}
			case []byte:
				if ti.NChar {
					writeBb = w.UCS2FromBytes(v)
				} else {
					writeBb = v
				}
			default:
				rv := reflect.ValueOf(v)
				k := rv.Kind()
				switch k {
				default:
					return fmt.Errorf("len unsupported type: %[1]T=%[1]s, kind=%[2]v", value, k)
				case reflect.Int32:
					s := string(rune(rv.Int()))
					if ti.NChar {
						writeBb = w.UCS2FromString(s)
					} else {
						writeBb = []byte(s)
					}
				case reflect.String:
					if ti.NChar {
						writeBb = w.UCS2FromString(rv.String())
					} else {
						writeBb = []byte(rv.String())
					}
				case reflect.Array:
					if ti.NChar {
						writeBb = w.UCS2FromBytes(rv.Bytes())
					} else {
						writeBb = rv.Bytes()
					}
				}
			}

			fieldLen := uint16(len(writeBb))
			if uint32(fieldLen) > typeLength {
				if !truncValues {
					return InputToolong{DataLen: uint32(fieldLen), TypeLen: typeLength}
				}
				writeBb = writeBb[:int(typeLength)]
				fieldLen = uint16(typeLength)
			}
			w.WriteUint16(fieldLen) // Field length.
			w.WriteBuffer(writeBb)
		default:
			return fmt.Errorf("unsupported type: %[1]T=%[1]s", ti.Name)
		}
		return nil
	case ti.T == typeIntN:
		if nullValue {
			w.WriteByte(0)
			return nil
		}
		w.WriteByte(ti.W) // Row field width.
		switch ti.W {
		case 1:
			switch v := value.(type) {
			case int8:
				w.WriteByte(byte(v))
			case byte:
				w.WriteByte(v)
			case int16:
				w.WriteByte(byte(v))
			case uint16:
				w.WriteByte(byte(v))
			case int32:
				w.WriteByte(byte(v))
			case uint32:
				w.WriteByte(byte(v))
			case int64:
				w.WriteByte(byte(v))
			case uint64:
				w.WriteByte(byte(v))
			case int:
				w.WriteByte(byte(v))
			case uint:
				w.WriteByte(byte(v))
			case float32:
				w.WriteByte(byte(v))
			case float64:
				w.WriteByte(byte(v))
			case string:
				iv, err := strconv.ParseInt(v, 10, 8)
				if err != nil {
					return fmt.Errorf("cannot convert string to int8 for param %q", param.Name)
				}
				w.WriteByte(byte(iv))

			case *int8:
				w.WriteByte(byte(*v))
			case *byte:
				w.WriteByte(*v)
			case *int16:
				w.WriteByte(byte(*v))
			case *uint16:
				w.WriteByte(byte(*v))
			case *int32:
				w.WriteByte(byte(*v))
			case *uint32:
				w.WriteByte(byte(*v))
			case *int64:
				w.WriteByte(byte(*v))
			case *uint64:
				w.WriteByte(byte(*v))
			case *int:
				w.WriteByte(byte(*v))
			case *uint:
				w.WriteByte(byte(*v))
			case *float32:
				w.WriteByte(byte(*v))
			case *float64:
				w.WriteByte(byte(*v))
			default:
				rv := reflect.ValueOf(v)
				switch {
				default:
					return fmt.Errorf("need byte or smaller for param @%s", param.Name)
				case rv.CanInt():
					w.WriteByte(byte(rv.Int()))
				case rv.Kind() == reflect.String:
					iv, err := strconv.ParseInt(rv.String(), 10, 8)
					if err != nil {
						return fmt.Errorf("cannot convert string to int8 for param %q", param.Name)
					}
					w.WriteByte(byte(iv))
				}
			}
		case 2:
			switch v := value.(type) {
			case int8:
				w.WriteUint16(uint16(v))
			case byte:
				w.WriteUint16(uint16(v))
			case int16:
				w.WriteUint16(uint16(v))
			case uint16:
				w.WriteUint16(uint16(v))
			case int32:
				w.WriteUint16(uint16(v))
			case uint32:
				w.WriteUint16(uint16(v))
			case int64:
				w.WriteUint16(uint16(v))
			case uint64:
				w.WriteUint16(uint16(v))
			case int:
				w.WriteUint16(uint16(v))
			case uint:
				w.WriteUint16(uint16(v))
			case float32:
				w.WriteUint16(uint16(v))
			case float64:
				w.WriteUint16(uint16(v))
			case string:
				iv, err := strconv.ParseInt(v, 10, 16)
				if err != nil {
					return fmt.Errorf("cannot convert string to int16 for param %q", param.Name)
				}
				w.WriteUint16(uint16(iv))

			case *int8:
				w.WriteUint16(uint16(*v))
			case *byte:
				w.WriteUint16(uint16(*v))
			case *int16:
				w.WriteUint16(uint16(*v))
			case *uint16:
				w.WriteUint16(uint16(*v))
			case *int32:
				w.WriteUint16(uint16(*v))
			case *uint32:
				w.WriteUint16(uint16(*v))
			case *int64:
				w.WriteUint16(uint16(*v))
			case *uint64:
				w.WriteUint16(uint16(*v))
			case *int:
				w.WriteUint16(uint16(*v))
			case *uint:
				w.WriteUint16(uint16(*v))
			case *float32:
				w.WriteUint16(uint16(*v))
			case *float64:
				w.WriteUint16(uint16(*v))
			default:
				rv := reflect.ValueOf(v)
				switch {
				default:
					return fmt.Errorf("need uint16 or smaller for param @%s", param.Name)
				case rv.CanInt():
					w.WriteUint16(uint16(rv.Int()))
				case rv.Kind() == reflect.String:
					iv, err := strconv.ParseInt(rv.String(), 10, 16)
					if err != nil {
						return fmt.Errorf("cannot convert string to int16 for param %q", param.Name)
					}
					w.WriteUint16(uint16(iv))
				}
			}
		case 4:
			switch v := value.(type) {
			case int8:
				w.WriteUint32(uint32(v))
			case byte:
				w.WriteUint32(uint32(v))
			case int16:
				w.WriteUint32(uint32(v))
			case uint16:
				w.WriteUint32(uint32(v))
			case int32:
				w.WriteUint32(uint32(v))
			case uint32:
				w.WriteUint32(uint32(v))
			case int64:
				w.WriteUint32(uint32(v))
			case uint64:
				w.WriteUint32(uint32(v))
			case int:
				w.WriteUint32(uint32(v))
			case uint:
				w.WriteUint32(uint32(v))
			case float32:
				w.WriteUint32(uint32(v))
			case float64:
				w.WriteUint32(uint32(v))
			case string:
				iv, err := strconv.ParseInt(v, 10, 32)
				if err != nil {
					return fmt.Errorf("cannot convert string to int32 for param %q", param.Name)
				}
				w.WriteUint32(uint32(iv))

			case *int8:
				w.WriteUint32(uint32(*v))
			case *byte:
				w.WriteUint32(uint32(*v))
			case *int16:
				w.WriteUint32(uint32(*v))
			case *uint16:
				w.WriteUint32(uint32(*v))
			case *int32:
				w.WriteUint32(uint32(*v))
			case *uint32:
				w.WriteUint32(uint32(*v))
			case *int64:
				w.WriteUint32(uint32(*v))
			case *uint64:
				w.WriteUint32(uint32(*v))
			case *int:
				w.WriteUint32(uint32(*v))
			case *uint:
				w.WriteUint32(uint32(*v))
			case *float32:
				w.WriteUint32(uint32(*v))
			case *float64:
				w.WriteUint32(uint32(*v))
			default:
				rv := reflect.ValueOf(v)
				switch {
				default:
					return fmt.Errorf("need uint32 or smaller for param @%s", param.Name)
				case rv.CanInt():
					w.WriteUint32(uint32(rv.Int()))
				case rv.Kind() == reflect.String:
					iv, err := strconv.ParseInt(rv.String(), 10, 32)
					if err != nil {
						return fmt.Errorf("cannot convert string to int32 for param %q", param.Name)
					}
					w.WriteUint32(uint32(iv))
				}
			}
		case 8:
			switch v := value.(type) {
			case int8:
				w.WriteUint64(uint64(v))
			case byte:
				w.WriteUint64(uint64(v))
			case int16:
				w.WriteUint64(uint64(v))
			case uint16:
				w.WriteUint64(uint64(v))
			case int32:
				w.WriteUint64(uint64(v))
			case uint32:
				w.WriteUint64(uint64(v))
			case int64:
				w.WriteUint64(uint64(v))
			case uint64:
				w.WriteUint64(uint64(v))
			case int:
				w.WriteUint64(uint64(v))
			case uint:
				w.WriteUint64(uint64(v))
			case float32:
				w.WriteUint64(uint64(v))
			case float64:
				w.WriteUint64(uint64(v))
			case string:
				iv, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					return fmt.Errorf("cannot convert string to int64 for param %q", param.Name)
				}
				w.WriteUint64(uint64(iv))

			case *int8:
				w.WriteUint64(uint64(*v))
			case *byte:
				w.WriteUint64(uint64(*v))
			case *int16:
				w.WriteUint64(uint64(*v))
			case *uint16:
				w.WriteUint64(uint64(*v))
			case *int32:
				w.WriteUint64(uint64(*v))
			case *uint32:
				w.WriteUint64(uint64(*v))
			case *int64:
				w.WriteUint64(uint64(*v))
			case *uint64:
				w.WriteUint64(uint64(*v))
			case *int:
				w.WriteUint64(uint64(*v))
			case *uint:
				w.WriteUint64(uint64(*v))
			case *float32:
				w.WriteUint64(uint64(*v))
			case *float64:
				w.WriteUint64(uint64(*v))
			default:
				rv := reflect.ValueOf(v)
				switch {
				default:
					return fmt.Errorf("need uint64 or smaller for param @%s", param.Name)
				case rv.CanInt():
					w.WriteUint64(uint64(rv.Int()))
				case rv.Kind() == reflect.String:
					iv, err := strconv.ParseInt(rv.String(), 10, 64)
					if err != nil {
						return fmt.Errorf("cannot convert string to int64 for param %q", param.Name)
					}
					w.WriteUint64(uint64(iv))
				}
			}
		}
		return nil
	case ti.T == typeBitN:
		if nullValue {
			w.WriteByte(0)
			return nil
		}
		w.WriteByte(ti.W) // Row field width.

		switch v := value.(type) {
		case *bool:
			value = *v
		}
		var writeValue byte
		switch v := value.(type) {
		case bool:
			if v {
				writeValue = 1
			}
		default:
			rv := reflect.ValueOf(v)
			if rv.Kind() == reflect.Bool {
				if rv.Bool() {
					writeValue = 1
				}
			} else {
				return fmt.Errorf("need bool for param @%s", param.Name)
			}
		}
		w.WriteByte(writeValue)
		return nil
	case ti.IsPrSc:
		// byte type
		// byte length (5, 9, 13, 17)
		// byte prec
		// byte scale
		if nullValue {
			_, err := w.Write(ctx, []byte{0})
			return err
		}
		// Local copy so encodeDecimalWire never mutates the caller's *big.Rat.
		var pv big.Rat
		type rater interface {
			Rat(r *big.Rat) *big.Rat
		}
		switch v := value.(type) {
		case **big.Rat:
			if v == nil || *v == nil {
				_, err := w.Write(ctx, []byte{0})
				return err
			}
			pv = **v
		case *big.Rat:
			if v == nil {
				_, err := w.Write(ctx, []byte{0})
				return err
			}
			pv = *v
		default:
			// Support types like github.com/woodsbury/decimal128 via Rat().
			if r, ok := v.(rater); ok {
				r.Rat(&pv)
			} else {
				return fmt.Errorf("need *big.Rat for param @%s", param.Name)
			}
		}

		// pow10 uses precomputed *big.Int (scale 0–38); no int64 overflow at scale 19+.
		payload, err := encodeDecimalWire(&pv, param.Scale)
		if err != nil {
			return fmt.Errorf("decimal value of (%s) too large for param %s %s", pv.String(), param.Name, ti.TypeString(param))
		}
		w.WriteByte(byte(len(payload)))
		w.WriteBuffer(payload)
		return nil
	case ti.T == typeFloatN:
		if nullValue {
			w.WriteByte(0)
			return nil
		}
		w.WriteByte(ti.W) // Row field width.

		var writeValue float64
		switch v := value.(type) {
		case float32:
			writeValue = float64(v)
		case float64:
			writeValue = float64(v)
		case byte:
			writeValue = float64(v)
		case int8:
			writeValue = float64(v)
		case uint16:
			writeValue = float64(v)
		case int16:
			writeValue = float64(v)
		case uint32:
			writeValue = float64(v)
		case int32:
			writeValue = float64(v)
		case uint64:
			writeValue = float64(v)
		case int64:
			writeValue = float64(v)
		case *big.Rat:
			writeValue, _ = v.Float64()

		case *float32:
			writeValue = float64(*v)
		case *float64:
			writeValue = float64(*v)
		case *byte:
			writeValue = float64(*v)
		case *int8:
			writeValue = float64(*v)
		case *uint16:
			writeValue = float64(*v)
		case *int16:
			writeValue = float64(*v)
		case *uint32:
			writeValue = float64(*v)
		case *int32:
			writeValue = float64(*v)
		case *uint64:
			writeValue = float64(*v)
		case *int64:
			writeValue = float64(*v)
		case **big.Rat:
			writeValue, _ = (*v).Float64()
		default:
			rv := reflect.ValueOf(v)
			if rv.CanFloat() {
				writeValue = rv.Float()
			} else {
				return fmt.Errorf("need numeric for param @%s", param.Name)
			}
		}

		if ti.W == 4 {
			w.WriteUint32(math.Float32bits(float32(writeValue)))
		} else {
			w.WriteUint64(math.Float64bits(writeValue))
		}
		return nil
	case ti.T == typeDateTimeN:
		if nullValue {
			w.WriteByte(0)
			return nil
		}
		w.WriteByte(ti.W) // Row field width.

		switch v := value.(type) {
		case *time.Time:
			value = *v
		}
		switch v := value.(type) {
		case time.Time:
			if v.Before(minDateTime) {
				return fmt.Errorf("time for @%s must be after %s", param.Name, minDateTime.String())
			}
			vNoTime := time.Date(v.Year(), v.Month(), v.Day(), 0, 0, 0, 0, v.Location())
			day := int64(vNoTime.Sub(zeroDateTime).Hours()) / 24
			sec := v.Sub(vNoTime).Seconds()
			w.WriteUint32(uint32(day))
			w.WriteUint32(uint32(sec * 300))
		default:
			return fmt.Errorf("need time.Time for param @%s", param.Name)
		}
		return nil
	case ti.Dt != 0:
		if nullValue {
			w.WriteByte(0)
			return nil
		}
		var v time.Time
		var dur time.Duration

		switch input := value.(type) {
		case *time.Time:
			if input != nil {
				v = *input
			} else {
				nullValue = true
			}
		case time.Time:
			v = input
		case time.Duration:
			dur = input
		default:
			return fmt.Errorf("need time.Time for param @%s", param.Name)
		}
		if nullValue {
			w.WriteByte(0)
			return nil
		}

		w.WriteByte(ti.W) // Row field width.

		// Days from 0001-01-01 in Gregorian.
		gregorianDays := func(year, yearday int) int {
			year0 := year - 1
			return year0*365 + year0/4 - year0/100 + year0/400 + yearday - 1
		}

		dateTime2 := func(t time.Time) (days int, seconds int, ns int) {
			// Days from 0001-01-01 (in same TZ as t).
			days = gregorianDays(t.Year(), t.YearDay())
			seconds = t.Second() + t.Minute()*60 + t.Hour()*60*60
			ns = t.Nanosecond()
			if days < 0 {
				days = 0
				seconds = 0
				ns = 0
			}
			max := gregorianDays(9999, 365)
			if days > max {
				days = max
				seconds = 59 + 59*60 + 23*60*60
				ns = 999999900
			}
			return
		}
		encodeTimeInt := func(w *PacketWriter, seconds, ns, scale int) {
			ns_total := int64(seconds)*1000*1000*1000 + int64(ns)
			t := ns_total / int64(math.Pow10(int(scale)*-1)*1e9)
			w.WriteByte(byte(t))
			w.WriteByte(byte(t >> 8))
			w.WriteByte(byte(t >> 16))
			w.WriteByte(byte(t >> 24))
			w.WriteByte(byte(t >> 32))
		}

		const timeScale = 7
		_, offset := v.Zone()
		if (ti.Dt & dtZone) != 0 {
			v = v.UTC()
		}
		days, seconds, ns := dateTime2(v)

		if dur > 0 {
			const NANO = 1_000_000_000
			nsX := dur.Nanoseconds()
			sX := nsX / NANO
			ns = int(nsX - (sX * NANO))
			seconds = int(sX)
		}

		if (ti.Dt & dtTime) != 0 {
			encodeTimeInt(w, seconds, ns, timeScale)
		}

		if (ti.Dt & dtDate) != 0 {
			w.WriteByte(byte(days))
			w.WriteByte(byte(days >> 8))
			w.WriteByte(byte(days >> 16))
		}

		if (ti.Dt & dtZone) != 0 {
			w.WriteUint16(uint16(offset / 60))
		}
		return nil
	case ti.T == typeMoneyN || ti.T == typeMoney || ti.T == typeMoneySmall:
		if nullValue {
			w.WriteByte(0)
			return nil
		}

		// Convert value to *big.Rat.
		var pv big.Rat
		type rater interface {
			Rat(r *big.Rat) *big.Rat
		}
		switch v := value.(type) {
		case **big.Rat:
			if v == nil || *v == nil {
				w.WriteByte(0)
				return nil
			}
			pv = **v
		case *big.Rat:
			if v == nil {
				w.WriteByte(0)
				return nil
			}
			pv = *v
		default:
			if r, ok := v.(rater); ok {
				r.Rat(&pv)
			} else {
				return fmt.Errorf("need *big.Rat for money param @%s, got %T", param.Name, value)
			}
		}

		// Money is stored as value × 10000.
		// Num / Denom == Value
		// Num / Denom * 10000 == StoredValue
		mult := big.NewInt(10000)
		num := new(big.Int).Set(pv.Num())
		denom := pv.Denom()
		num.Mul(num, mult)
		num.Div(num, denom)

		// Determine the width to use.
		width := ti.W
		if width == 0 {
			// Fixed types (typeMoney, typeMoneySmall) use their typeInfo Len.
			if ti.T == typeMoney {
				width = 8
			} else {
				width = 4
			}
		}

		if ti.T == typeMoneyN {
			w.WriteByte(width) // Row field width.
		}

		if width == 4 {
			// SmallMoney: 4 bytes, int32.
			w.WriteUint32(uint32(num.Int64()))
		} else {
			// Money: 8 bytes, but stored in special format.
			// SQL Server Money is stored as two 32-bit parts: high 4 bytes first, then low 4 bytes.
			val := num.Int64()
			high := uint32(val >> 32)
			low := uint32(val)
			w.WriteUint32(high)
			w.WriteUint32(low)
		}
		return nil
	case ti.T == typeGuid:
		if nullValue {
			w.WriteByte(0)
			return nil
		}

		// Apply GUID byte order: reverse Data1 (0-3), Data2 (4-5), Data3 (6-7).
		reverse := func(b []byte) {
			for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
				b[i], b[j] = b[j], b[i]
			}
		}

		var guidBytes []byte

		switch v := value.(type) {
		case string:
			// Parse the UUID string (format: XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX).
			uuidStr := strings.ReplaceAll(v, "-", "")
			if len(uuidStr) != 32 {
				return fmt.Errorf("invalid GUID format for param @%s: %q", param.Name, v)
			}
			guidBytes = make([]byte, 16)
			_, err := hex.Decode(guidBytes, []byte(uuidStr))
			if err != nil {
				return fmt.Errorf("invalid GUID hex for param @%s: %w", param.Name, err)
			}
		case *string:
			if v == nil {
				w.WriteByte(0)
				return nil
			}
			uuidStr := strings.ReplaceAll(*v, "-", "")
			if len(uuidStr) != 32 {
				return fmt.Errorf("invalid GUID format for param @%s: %q", param.Name, *v)
			}
			guidBytes = make([]byte, 16)
			_, err := hex.Decode(guidBytes, []byte(uuidStr))
			if err != nil {
				return fmt.Errorf("invalid GUID hex for param @%s: %w", param.Name, err)
			}
		case []byte:
			if len(v) != 16 {
				return fmt.Errorf("GUID []byte must be 16 bytes for param @%s, got %d", param.Name, len(v))
			}
			guidBytes = make([]byte, 16)
			copy(guidBytes, v)
		case *[]byte:
			if v == nil {
				w.WriteByte(0)
				return nil
			}
			if len(*v) != 16 {
				return fmt.Errorf("GUID []byte must be 16 bytes for param @%s, got %d", param.Name, len(*v))
			}
			guidBytes = make([]byte, 16)
			copy(guidBytes, *v)
		case [16]byte:
			guidBytes = make([]byte, 16)
			copy(guidBytes, v[:])
		case *[16]byte:
			if v == nil {
				w.WriteByte(0)
				return nil
			}
			guidBytes = make([]byte, 16)
			copy(guidBytes, v[:])
		default:
			// Try reflection for custom [16]byte types like `type GUID [16]byte`.
			rv := reflect.ValueOf(value)
			if rv.Kind() == reflect.Ptr {
				if rv.IsNil() {
					w.WriteByte(0)
					return nil
				}
				rv = rv.Elem()
			}
			if rv.Kind() == reflect.Array && rv.Len() == 16 && rv.Type().Elem().Kind() == reflect.Uint8 {
				guidBytes = make([]byte, 16)
				for i := 0; i < 16; i++ {
					guidBytes[i] = byte(rv.Index(i).Uint())
				}
			} else {
				return fmt.Errorf("need string, []byte, or [16]byte for GUID param @%s, got %T", param.Name, value)
			}
		}

		reverse(guidBytes[0:4])
		reverse(guidBytes[4:6])
		reverse(guidBytes[6:8])

		w.WriteByte(16) // Row field width.
		w.WriteBuffer(guidBytes)
		return nil
	case ti.T == typeXml:
		if nullValue {
			w.WriteUint64(textNULL)
			return nil
		}

		// Get XML data as bytes.
		var xmlData []byte
		switch v := value.(type) {
		case string:
			xmlData = []byte(v)
		case *string:
			if v == nil {
				w.WriteUint64(textNULL)
				return nil
			}
			xmlData = []byte(*v)
		case []byte:
			xmlData = v
		case *[]byte:
			if v == nil {
				w.WriteUint64(textNULL)
				return nil
			}
			xmlData = *v
		default:
			return fmt.Errorf("need string or []byte for XML param @%s, got %T", param.Name, value)
		}

		if len(xmlData) == 0 {
			w.WriteUint64(0)
			w.WriteUint32(0)
			return nil
		}

		// Write PLP format: unknown size, then chunks.
		w.WriteUint64(textUnknown)
		w.WriteUint32(uint32(len(xmlData)))
		w.WriteBuffer(xmlData)
		w.WriteUint32(0) // End of chunks.
		return nil
	}
}

// incompleteUTF8Len returns the length of a UTF-8 character cut off at the
// end of b, 0 to 3.
func incompleteUTF8Len(b []byte) int {
	for i := len(b) - 1; i >= 0 && i > len(b)-utf8.UTFMax; i-- {
		if !utf8.RuneStart(b[i]) {
			continue
		}
		if utf8.FullRune(b[i:]) {
			return 0
		}
		return len(b) - i
	}
	return 0
}

type paramTypeInfo struct {
	typeWidth
	typeInfo
}

func getParamTypeInfo(tdsVer *semver.Version, paramType rdb.Type) (paramTypeInfo, error) {
	var ti paramTypeInfo
	var found bool

	ti.typeWidth, found = sqlTypeLookup[paramType]
	if !found {
		return ti, fmt.Errorf("sql type not setup: %d", paramType)
	}
	ti.typeInfo, found = typeInfoLookup[driverType(ti.T)]
	if !found {
		return ti, fmt.Errorf("Driver type not found: %d", ti.T)
	}
	if ti.MinVer != nil && tdsVer.Comp(ti.MinVer) < 0 {
		return ti, fmt.Errorf("param type %s does not work with %s", ti.SqlName, tdsVer.String())
	}
	return ti, nil
}

func encodeParam(ctx context.Context, w *PacketWriter, truncValues bool, tdsVer *semver.Version, param *rdb.Param, value interface{}, collation [5]byte) error {
	// Write field name.
	if len(param.Name) == 0 {
		w.WriteByte(0) // No name. Length zero.
	} else {
		nameUtf16 := w.UCS2Prefixed("@", param.Name)
		w.WriteByte(byte(len(nameUtf16) / 2))
		w.WriteBuffer(nameUtf16)
	}
	// Status flag. 0 = normal, 1 = output parameter.
	if param.Out {
		w.WriteByte(1)
	} else {
		w.WriteByte(0)
	}

	ti, err := getParamTypeInfo(tdsVer, param.Type)
	if err != nil {
		return err
	}

	err = encodeType(w, ti, param, collation)
	if err != nil {
		return err
	}
	return encodeValue(ctx, w, ti, param, truncValues, value)
}

type colFlags struct {
	Nullable        bool
	Serial          bool
	Key             bool
	SparseColumnSet bool
	Encrypted       bool // Always Encrypted; crypto metadata follows when negotiated.
	NullableUnknown bool
}

func colFlagsFromSlice(flags []byte) colFlags {
	return colFlags{
		Nullable:        flags[0]&(1<<0) != 0,
		Serial:          flags[0]&(1<<4) != 0,
		SparseColumnSet: flags[1]&(1<<2) != 0,
		Encrypted:       flags[1]&(1<<3) != 0,
		Key:             flags[1]&(1<<6) != 0,
		NullableUnknown: flags[1]&(1<<7) != 0,
	}
}
func colFlagsToSlice(cf colFlags) []byte {
	var f0, f1 byte
	if cf.Nullable {
		f0 |= (1 << 0)
	}
	if cf.Serial {
		f0 |= (1 << 4)
	}
	if cf.SparseColumnSet {
		f1 |= (1 << 2)
	}
	if cf.Key {
		f1 |= (1 << 6)
	}
	if cf.NullableUnknown {
		f1 |= (1 << 7)
	}
	return []byte{f0, f1}
}

func decodeColumnInfo(read uconv.PanicReader) *SQLColumn {
	userType := binary.LittleEndian.Uint32(read(4)) // userType
	flags := colFlagsFromSlice(read(2))
	column := decodeTypeInfo(read, userType, flags)
	column.wireEncrypted = flags.Encrypted
	return column
}

// decodeTypeInfo reads a TYPE_INFO: the type byte and what follows it.
// Column metadata has it after the user type and flags; the crypto metadata
// of an encrypted column has it after the user type only.
func decodeTypeInfo(read uconv.PanicReader, userType uint32, flags colFlags) *SQLColumn {
	driverType := driverType(read(1)[0])

	info, ok := typeInfoLookup[driverType]
	if !ok {
		panic(recoverError{fmt.Errorf("not a known type: 0x%X (UserType: %d, flags: %v)", int(driverType), userType, flags)})
	}

	/*
		byte-0
		0 fNullable
		1 fCaseSen
		2 usUpdateable (2bit)
		4 fIdentity
		5 fComputed
		6 usReservedODBC (2bit)

		byte-1
		0 fFixedLenCLRType
		1	FRESERVEDBIT
		2	fSparseColumnSet
		3	fEncrypted
		4	usReserved3; (introduced in TDS 7.4)
		5 fHidden
		6 fKey
		7 fNullableUnknown
	*/
	if flags.SparseColumnSet {
		panic(recoverError{fmt.Errorf("sparse column set requested, but not supported")})
	}
	column := &SQLColumn{
		Column: rdb.Column{
			Nullable: flags.Nullable,
			Serial:   flags.Serial,
			Key:      flags.Key,
		},
		code: driverType,
		info: info,
	}

	// TYPE_INFO forms (MS-TDS 2.2.5.6 / grammar TYPE_INFO):
	//   FIXEDLENTYPE
	//   VARLENTYPE TYPE_VARLEN [COLLATION]           — e.g. INTN max size, nvarchar
	//   VARLENTYPE TYPE_VARLEN PRECISION SCALE     — decimal/numeric
	//   VARLENTYPE SCALE                            — time/datetime2/datetimeoffset (TDS 7.3)
	//   VARLENTYPE                                  — date (TDS 7.3; no TYPE_VARLEN, no SCALE)
	//   PARTLENTYPE ...
	// DATE MUST NOT have TYPE_VARLEN in TYPE_INFO; TIME/DATETIME2/DTO MUST NOT
	// have TYPE_VARLEN — only SCALE (info.Len==1 reads that SCALE byte into Length).
	if info.Fixed {
		column.Length = int(info.Len)
	} else {
		switch info.Len {
		case 1:
			column.Length = int(read(1)[0])
		case 2:
			column.Length = int(binary.LittleEndian.Uint16(read(2)))
			if info.Max && column.Length == 0xffff {
				column.Unlimit = true
			}
		case 4:
			column.Length = int(binary.LittleEndian.Uint32(read(4)))
		}
	}
	column.Column.Type = info.Specific
	if column.Column.Type == 0 && info.SpecificMap != nil {
		column.Column.Type = info.SpecificMap[byte(column.Length)]
	}
	column.Column.Generic = info.Generic

	if info.IsText {
		copy(column.Collation[:], read(5))
	}
	if info.IsPrSc {
		column.Precision = int(read(1)[0])
		column.Scale = int(read(1)[0])
	}
	// time/datetime2/datetimeoffset: the single TYPE_INFO byte is SCALE (0..7).
	if info.Dt != 0 && info.Len == 1 {
		column.Scale = column.Length
	}

	// XML type has optional schema info.
	if driverType == typeXml {
		schemaPresent := read(1)[0]
		if schemaPresent != 0 {
			// Skip database name (BVarChar: 1-byte length + string).
			dbNameLen := int(read(1)[0])
			if dbNameLen > 0 {
				read(dbNameLen * 2) // UTF-16LE
			}
			// Skip owning schema name (BVarChar: 1-byte length + string).
			schemaNameLen := int(read(1)[0])
			if schemaNameLen > 0 {
				read(schemaNameLen * 2) // UTF-16LE
			}
			// Skip schema collection name (USVarChar: 2-byte length + string).
			collectionNameLen := int(binary.LittleEndian.Uint16(read(2)))
			if collectionNameLen > 0 {
				read(collectionNameLen * 2) // UTF-16LE
			}
		}
		column.Unlimit = true // XML uses PLP format.
	}

	return column
}

type writeField func(c *rdb.Column, value *rdb.DriverValue, assign rdb.Assigner) error

// decodeNCharUTF8 decodes UTF-16LE into a connection-local scratch buffer.
// The returned slice is valid only until the next decodeNCharUTF8 call; set MustCopy when retaining.
func (tds *Connection) decodeNCharUTF8(raw []byte) []byte {
	tds.utf8Scratch = uconv.Decode.AppendBytes(tds.utf8Scratch[:0], raw)
	return tds.utf8Scratch
}

// appendPLPNCharUTF8 appends the UTF-8 form of one PLP nvarchar chunk to dst.
//
// A chunk may end inside a code unit or a surrogate pair. The first held bytes
// of tail are such an end of the previous chunk; they are decoded with the
// start of chunk, and the end of chunk takes their place. tail belongs to the
// caller, not to msgBuf, so fill() cannot clobber it. Returns dst and the new
// number of held bytes.
func appendPLPNCharUTF8(dst []byte, chunk []byte, tail *[3]byte, held int) ([]byte, int) {
	if held > 0 {
		// At least four bytes of chunk finish the held unit or pair, so the
		// bytes left out again lie inside chunk.
		var joined [len(tail) + 4]byte
		copy(joined[:], tail[:held])
		taken := copy(joined[held:], chunk)
		end := held + taken
		var left int
		dst, left = uconv.Decode.AppendComplete(dst, joined[:end])
		if taken == len(chunk) {
			return dst, copy(tail[:], joined[end-left:end])
		}
		chunk = chunk[taken-left:]
	}
	dst, left := uconv.Decode.AppendComplete(dst, chunk)
	return dst, copy(tail[:], chunk[len(chunk)-left:])
}

// directPrep returns Prep destination for column when the valuer supports
// DriverValuerPrep, there is no converter, and a prep pointer is set.
func (tds *Connection) directPrep(column *SQLColumn) (prep interface{}, defNull interface{}, ok bool) {
	vp, is := tds.val.(rdb.DriverValuerPrep)
	if !is || vp.HasConverter(column.Index) {
		return nil, nil, false
	}
	prep = vp.PrepAt(column.Index)
	if prep == nil {
		return nil, nil, false
	}
	return prep, vp.FieldNull(column.Index), true
}

func (tds *Connection) decodeFieldValue(read uconv.PanicReader, column *SQLColumn, resultWf writeField, reportRow bool) {
	if column.enc != nil {
		tds.decodeEncryptedValue(read, column, resultWf, reportRow)
		return
	}
	tds.decodePlainValue(read, column, resultWf, reportRow)
}

// decodePlainValue decodes one value of column as the wire carries it.
func (tds *Connection) decodePlainValue(read uconv.PanicReader, column *SQLColumn, resultWf writeField, reportRow bool) {
	sc := &column.Column
	var err error
	defer func() {
		if err != nil {
			panic(recoverError{err: err})
		}
	}()

	var prep interface{}
	var defNull interface{}
	havePrep := false
	if reportRow {
		prep, defNull, havePrep = tds.directPrep(column)
	}

	// emit writes into tds.dv to avoid a heap DriverValue per cell.
	emit := func(null bool, value interface{}, mustCopy, more, chunked bool) {
		if !reportRow {
			return
		}
		tds.dv = rdb.DriverValue{
			Value:    value,
			Null:     null,
			MustCopy: mustCopy,
			More:     more,
			Chunked:  chunked,
		}
		err = resultWf(sc, &tds.dv, nil)
	}

	// doneDirect records a DirectAssign result; returns true if caller should return.
	doneDirect := func(handled bool, e error) bool {
		if !handled {
			return false
		}
		err = e
		return true
	}

	if column.Unlimit {
		totalSize := binary.LittleEndian.Uint64(read(8))

		if totalSize == textNULL {
			emit(true, nil, false, false, false)
			return
		}
		sizeUnknown := totalSize == textUnknown

		// For XML type, collect all chunks and decode BINXML to text XML.
		if column.code == typeXml {
			var allData []byte
			for {
				chunkSize := int(binary.LittleEndian.Uint32(read(4)))
				if chunkSize == 0 {
					break
				}
				chunk := make([]byte, chunkSize)
				copy(chunk, read(chunkSize))
				allData = append(allData, chunk...)
			}

			if len(allData) == 0 {
				emit(false, []byte{}, false, false, false)
				return
			}

			var xmlText []byte
			// SQL Server sends XML as either UTF-16LE text or BINXML (binary XML).
			// BINXML is sent when using the .NET SqlClient; other clients get UTF-16LE.
			// Check for BINXML signature (0xDF 0xFF) to determine format.
			if len(allData) >= 2 && allData[0] == 0xDF && allData[1] == 0xFF {
				var err error
				xmlText, err = decodeBinXML(allData)
				if err != nil {
					panic(recoverError{fmt.Errorf("failed to decode BINXML: %w", err)})
				}
			} else {
				// UTF-16LE text XML - convert to UTF-8.
				xmlText = uconv.Decode.ToBytes(allData)
			}
			emit(false, xmlText, false, false, false)
			return
		}

		// nvarchar(max) / NChar PLP: stream-decode into one owned UTF-8 buffer and
		// emit once. Avoids multi-emit chunked valuer assembly.
		if column.info.NChar {
			var out []byte
			if !sizeUnknown && totalSize > 0 && totalSize < uint64(^uint(0)>>1) {
				// totalSize is UTF-16 wire bytes; ASCII UTF-8 is half that.
				out = make([]byte, 0, int(totalSize/2))
			}
			var tail [3]byte
			held := 0
			for {
				chunkSize := int(binary.LittleEndian.Uint32(read(4)))
				if chunkSize == 0 {
					break
				}
				out, held = appendPLPNCharUTF8(out, read(chunkSize), &tail, held)
			}
			// A high surrogate left at the end becomes U+FFFD; an odd byte is dropped.
			out = uconv.Decode.AppendBytes(out, tail[:held])
			if out == nil {
				out = []byte{}
			}
			if havePrep {
				if doneDirect(rdb.DirectAssignBytes(prep, out, false, false, defNull)) {
					return
				}
			}
			// out is a fresh owned allocation (or empty); valuer need not copy.
			emit(false, out, false, false, false)
			return
		}

		// Non-NChar PLP (varchar(max), varbinary(max), …): chunked emit.
		useChunks := false
		first := true
		for {
			chunkSize := int(binary.LittleEndian.Uint32(read(4)))
			if chunkSize == 0 {
				if useChunks || totalSize == 0 {
					emit(false, []byte{}, false, false, useChunks)
				}
				break
			}
			if first {
				useChunks = sizeUnknown || totalSize != uint64(chunkSize)
			}

			// View into message buffer; valuer copies if it retains the value.
			value := read(chunkSize)
			emit(false, value, true, useChunks, useChunks)
			first = false
		}
		return
	}

	dataLen := 0
	isNull := false

	if column.info.Table {
		// Types text, ntext, and image.
		// TDS format:
		// 1. TextPointer: 1-byte length + N bytes (0 = NULL)
		// 2. Timestamp: 8 bytes (fixed)
		// 3. Data length: 4-byte LONGLEN (0xFFFFFFFF = NULL)
		// 4. Data: N bytes
		textPtrLen := read(1)[0]
		if textPtrLen == 0 {
			isNull = true
		} else {
			read(int(textPtrLen)) // Skip TextPointer
			read(8)               // Skip Timestamp
		}
	}

	if column.info.Fixed {
		dataLen = int(column.info.Len)
	} else {
		switch column.info.Len {
		case 0:
			fallthrough
		case 1:
			dataLen = int(read(1)[0])
			isNull = dataLen == 0xFF
		case 2:
			dataLen = int(binary.LittleEndian.Uint16(read(2)))
			isNull = dataLen == 0xFFFF
		case 4:
			dataLen = int(binary.LittleEndian.Uint32(read(4)))
			isNull = dataLen == -1 // 0xFFFFFFFF
		}
	}

	if column.info.Bytes || column.code == typeGuid {
		if isNull {
			if havePrep {
				if doneDirect(rdb.DirectAssignBytes(prep, nil, true, false, defNull)) {
					return
				}
			}
			emit(true, nil, false, false, false)
			return
		}
		raw := read(dataLen)
		if column.code == typeGuid {
			// GUID needs a mutable copy for byte-order swaps.
			value := make([]byte, dataLen)
			copy(value, raw)
			reverse := func(b []byte) {
				for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
					b[i], b[j] = b[j], b[i]
				}
			}
			bytesToGuidString := func(u []byte) string {
				reverse(u[0:4])
				reverse(u[4:6])
				reverse(u[6:8])
				return fmt.Sprintf("%X-%X-%X-%X-%X", u[0:4], u[4:6], u[6:8], u[8:10], u[10:])
			}
			guidStr := bytesToGuidString(value)
			if havePrep {
				if doneDirect(rdb.DirectAssignString(prep, guidStr, false, defNull)) {
					return
				}
			}
			emit(false, guidStr, false, false, false)
			return
		}
		if column.info.NChar {
			decoded := tds.decodeNCharUTF8(raw)
			if havePrep {
				if doneDirect(rdb.DirectAssignBytes(prep, decoded, false, true, defNull)) {
					return
				}
			}
			emit(false, decoded, true, false, false)
			return
		}
		// View into message buffer; valuer copies if it retains the value.
		if havePrep {
			if doneDirect(rdb.DirectAssignBytes(prep, raw, false, true, defNull)) {
				return
			}
		}
		emit(false, raw, true, false, false)
		return
	}

	if dataLen == 0 || column.code == typeNull {
		if havePrep {
			// Prefer int-style null for unknown; bytes null also uses assignNullPrep.
			if doneDirect(rdb.DirectAssignBytes(prep, nil, true, false, defNull)) {
				return
			}
		}
		emit(true, nil, false, false, false)
		return
	}

	if column.info.Fixed {
		bb := read(int(column.info.Len))

		switch column.code {
		case typeBool:
			v := bb[0] != 0
			if havePrep {
				if doneDirect(rdb.DirectAssignBool(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeByte:
			v := bb[0]
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, int64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeInt16:
			v := int16(binary.LittleEndian.Uint16(bb))
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, int64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeInt32:
			v := int32(binary.LittleEndian.Uint32(bb))
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, int64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeInt64:
			v := int64(binary.LittleEndian.Uint64(bb))
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeFloat32:
			v := math.Float32frombits(binary.LittleEndian.Uint32(bb))
			if havePrep {
				if doneDirect(rdb.DirectAssignFloat(prep, float64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeFloat64:
			v := math.Float64frombits(binary.LittleEndian.Uint64(bb))
			if havePrep {
				if doneDirect(rdb.DirectAssignFloat(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeDateTime:
			dt := time.Duration(binary.LittleEndian.Uint32(bb))
			tm := time.Duration(binary.LittleEndian.Uint32(bb[4:]))
			t := time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)
			v := t.Add(time.Hour*24*dt + time.Millisecond*tm*1000/300)
			if havePrep {
				if doneDirect(rdb.DirectAssignTime(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeMoney:
			// Money: 8 bytes stored as high 4 bytes + low 4 bytes, value × 10000.
			high := int64(binary.LittleEndian.Uint32(bb[0:4]))
			low := int64(binary.LittleEndian.Uint32(bb[4:8]))
			rawVal := (high << 32) | low
			v := big.NewRat(rawVal, 10000)
			if havePrep {
				if doneDirect(rdb.DirectAssignRat(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case typeMoneySmall:
			// SmallMoney: 4 bytes int32, value × 10000.
			rawVal := int64(int32(binary.LittleEndian.Uint32(bb)))
			v := big.NewRat(rawVal, 10000)
			if havePrep {
				if doneDirect(rdb.DirectAssignRat(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		default:
			panic(recoverError{fmt.Errorf("unhandled fixed type: %v", column.code)})
		}
	}

	if column.code == typeIntN {
		// Valid TYPE_VARBYTE lengths: 0 (null, handled above), 1, 2, 4, 8.
		// dataLen 3 almost always means a prior column over-read and stole this
		// field's length prefix (classic after time(0)/datetime2(0) mis-size).
		switch dataLen {
		case 1:
			v := int8(read(1)[0])
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, int64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
		case 2:
			v := int16(binary.LittleEndian.Uint16(read(2)))
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, int64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
		case 4:
			v := int32(binary.LittleEndian.Uint32(read(4)))
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, int64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
		case 8:
			v := int64(binary.LittleEndian.Uint64(read(8)))
			if havePrep {
				if doneDirect(rdb.DirectAssignInt(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
		default:
			panic(recoverError{err: fmt.Errorf("proto error IntN, unknown data len %d (stream likely desynced by a prior column)", dataLen)})
		}
		return
	}

	if column.code == typeBitN {
		switch dataLen {
		case 1:
			v := read(1)[0] != 0
			if havePrep {
				if doneDirect(rdb.DirectAssignBool(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
		default:
			panic(recoverError{err: fmt.Errorf("proto error BitN, unknown data len %d", dataLen)})
		}
		return
	}

	if column.info.IsPrSc {
		// Use pow10 (big.Int): getMult's int64 overflows for scale >= 19,
		// which garbled values like decimal(38,20) 1234.567891 → ~15896.516.
		all := read(dataLen)
		v := decodeDecimalWire(all, column.Scale)
		emit(false, v, false, false, false)
		return
	}

	if column.code == typeFloatN {
		switch dataLen {
		case 4:
			v := math.Float32frombits(binary.LittleEndian.Uint32(read(4)))
			if havePrep {
				if doneDirect(rdb.DirectAssignFloat(prep, float64(v), false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		case 8:
			v := math.Float64frombits(binary.LittleEndian.Uint64(read(8)))
			if havePrep {
				if doneDirect(rdb.DirectAssignFloat(prep, v, false, defNull)) {
					return
				}
			}
			emit(false, v, false, false, false)
			return
		default:
			panic(recoverError{err: fmt.Errorf("proto error FloatN, unknown data len %d", dataLen)})
		}
	}

	if column.code == typeMoneyN {
		switch dataLen {
		case 4:
			// SmallMoney: 4 bytes int32, value × 10000.
			rawVal := int64(int32(binary.LittleEndian.Uint32(read(4))))
			emit(false, big.NewRat(rawVal, 10000), false, false, false)
			return
		case 8:
			// Money: 8 bytes stored as high 4 bytes + low 4 bytes, value × 10000.
			bb := read(8)
			high := int64(binary.LittleEndian.Uint32(bb[0:4]))
			low := int64(binary.LittleEndian.Uint32(bb[4:8]))
			rawVal := (high << 32) | low
			emit(false, big.NewRat(rawVal, 10000), false, false, false)
			return
		default:
			panic(recoverError{err: fmt.Errorf("proto error MoneyN, unknown data len %d", dataLen)})
		}
	}

	if column.code == typeDateTimeN {
		switch dataLen {
		case 8:
			dt := time.Duration(int64(binary.LittleEndian.Uint32(read(4)))*24) * time.Hour
			tmf := float64(binary.LittleEndian.Uint32(read(4)))
			// tmf counts 300 per second, from midnight.
			tm := time.Duration(int64(tmf / 300 * 1000000000))

			v := zeroDateTime.Add(dt).Add(tm)
			emit(false, v, false, false, false)
			return
		default:
			panic(recoverError{err: fmt.Errorf("proto error DateTimeN, unknown data len %d", dataLen)})
		}
	}

	if column.info.Dt != 0 {
		// MS-TDS TYPE_VARBYTE for BYTELEN_TYPE (date/time/datetime2/dto):
		//   GEN_NULL (%x00) already handled via dataLen==0, or
		//   BYTELEN + payload. Always read the full payload first so the stream
		//   stays aligned even if the value layout is unexpected.
		//
		// Layout (MS-TDS 2.2.5.5.1.8):
		//   date:               3-byte days since 0001-01-01
		//   time(n):            LE ticks of 10^-n s; 3/4/5 bytes by scale
		//   datetime2(n):       time(n) || date
		//   datetimeoffset(n):  datetime2(n) || int16 minutes from UTC
		//
		// Do not panic after reading dataLen: aborting mid-row leaves remaining
		// columns unread (desync). Best-effort decode; ignore trailing bytes.
		buf := read(dataLen)
		v := decodeDateTimePayload(column.info.Dt, column.Scale, column.Length, buf)
		if column.info.Dt == dtTime {
			if tm, ok := v.(time.Duration); ok {
				emit(false, tm, false, false, false)
			} else {
				emit(false, time.Duration(0), false, false, false)
			}
			return
		}
		if t, ok := v.(time.Time); ok {
			emit(false, t, false, false, false)
		} else {
			emit(false, zeroDateN(time.UTC), false, false, false)
		}
		return
	}

	panic(recoverError{err: fmt.Errorf("unsupported data type: %s", column.info.Name)})
}
