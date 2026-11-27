package packer

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
)

// EncodeBencode encodes arbitrary Go values into strict BEP-3 / BEP-52 Bencode format:
// - int, int64, uint64 -> i<num>e
// - string, []byte -> <len>:<bytes>
// - []any, []string, [][]string -> l...e
// - map[string]any, map[string][]string, map[string][]byte -> d...e (keys sorted lexicographically by raw bytes)
func EncodeBencode(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeBencode(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeBencode(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case int:
		buf.WriteByte('i')
		buf.WriteString(strconv.Itoa(val))
		buf.WriteByte('e')
	case int64:
		buf.WriteByte('i')
		buf.WriteString(strconv.FormatInt(val, 10))
		buf.WriteByte('e')
	case uint64:
		buf.WriteByte('i')
		buf.WriteString(strconv.FormatUint(val, 10))
		buf.WriteByte('e')
	case string:
		buf.WriteString(strconv.Itoa(len(val)))
		buf.WriteByte(':')
		buf.WriteString(val)
	case []byte:
		buf.WriteString(strconv.Itoa(len(val)))
		buf.WriteByte(':')
		buf.Write(val)
	case []string:
		buf.WriteByte('l')
		for _, item := range val {
			if err := writeBencode(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case [][]string:
		buf.WriteByte('l')
		for _, item := range val {
			if err := writeBencode(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case []any:
		buf.WriteByte('l')
		for _, item := range val {
			if err := writeBencode(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case map[string]any:
		buf.WriteByte('d')
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := writeBencode(buf, k); err != nil {
				return err
			}
			if err := writeBencode(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case map[string][]string:
		buf.WriteByte('d')
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := writeBencode(buf, k); err != nil {
				return err
			}
			if err := writeBencode(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case map[string][]byte:
		buf.WriteByte('d')
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := writeBencode(buf, k); err != nil {
				return err
			}
			if err := writeBencode(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	default:
		return fmt.Errorf("unsupported bencode type %T", v)
	}
	return nil
}
