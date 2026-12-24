package worker

import (
	"context"
	"encoding/json"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// Field is one argument of CallSecret: a name and a value held as bytes.
type Field struct {
	Name  string
	Value []byte
}

// CallSecret is Call for a request whose args are fields with byte values, such as a login and a password (SR1 L16):
// the frame is written by hand into a []byte, never through a Go string, and zeroed as soon as it is sent. The
// caller wipes its own values. Best effort, as vaultd's: the WebSocket library may copy the frame into its own
// buffer.
func (c *Conn) CallSecret(ctx context.Context, op string, args []Field, timeout time.Duration) (json.RawMessage,
	error) {
	if timeout <= 0 {
		timeout = Timeout(op)
	}
	cl := &call{done: make(chan answer, 1)}
	id, err := c.register(cl)
	if err != nil {
		return nil, err
	}
	frame := secretFrame(id, op, args)
	err = c.write(ctx, websocket.MessageText, frame)
	clear(frame)
	if err != nil {
		c.forget(id, ErrClosed)
		return nil, err
	}
	return c.wait(ctx, id, cl, timeout)
}

// secretFrame is {"id":id,"op":op,"args":{name:value,...}} with every value written as a JSON string.
func secretFrame(id uint32, op string, args []Field) []byte {
	n := 64 + len(op)
	for _, f := range args {
		n += len(f.Name) + 6*len(f.Value) + 8
	}
	b := make([]byte, 0, n) // large enough: the frame is never copied by a growing append
	b = append(b, `{"id":`...)
	b = strconv.AppendUint(b, uint64(id), 10)
	b = append(b, `,"op":`...)
	b = appendJSONString(b, []byte(op))
	b = append(b, `,"args":{`...)
	for i, f := range args {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendJSONString(b, []byte(f.Name))
		b = append(b, ':')
		b = appendJSONString(b, f.Value)
	}
	return append(b, "}}"...)
}

const hexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON string: quotes, backslashes and control characters escaped, bytes that are not
// UTF-8 replaced with U+FFFD.
func appendJSONString(b, s []byte) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\':
				b = append(b, '\\', c)
			case c < 0x20:
				b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			default:
				b = append(b, c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(s[i:])
		if r == utf8.RuneError && size == 1 {
			b = append(b, `�`...)
		} else {
			b = append(b, s[i:i+size]...)
		}
		i += size
	}
	return append(b, '"')
}
