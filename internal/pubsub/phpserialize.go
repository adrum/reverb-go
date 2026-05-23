package pubsub

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/laravel/reverb-go/internal/apps"
)

// PHP `serialize()` codec scoped to what Laravel Reverb publishes on the
// scaling channel. Reverb's wire format is JSON-outside / PHP-serialize-inside
// for the `application` field only; this file just round-trips that one field.
//
// Grammar fragment supported:
//   N;                                       null
//   b:0;     b:1;                            bool
//   i:42;                                    int
//   d:1.5;                                   float
//   s:5:"hello";                             string (length is bytes)
//   a:N:{ key val key val ... }              array (N elements)
//   O:CL:"ClassName":N:{ propname val ... }  object with N properties
//
// Protected property names appear as "\0*\0name" (length includes the NULs).
// Private property names appear as "\0Class\0name".

// marshalApplication emits exactly what `serialize(new Application(...))`
// produces in PHP, for Laravel\Reverb\Application's 11 protected properties.
func marshalApplication(a *apps.Application) string {
	props := []phpProp{
		{name: "id", value: phpStr(a.ID)},
		{name: "key", value: phpStr(a.Key)},
		{name: "secret", value: phpStr(a.Secret)},
		{name: "pingInterval", value: phpInt(a.PingInterval)},
		{name: "activityTimeout", value: phpInt(a.ActivityTimeout)},
		{name: "allowedOrigins", value: phpStringList(a.AllowedOrigins)},
		{name: "maxMessageSize", value: phpInt(a.MaxMessageSize)},
		{name: "maxConnections", value: phpIntPtr(a.MaxConnections)},
		{name: "acceptClientEventsFrom", value: phpStr(a.AcceptClientEventsFrom)},
		{name: "rateLimiting", value: phpRateLimiting(a.RateLimiting)},
		{name: "options", value: phpAnyMap(a.Options)},
	}
	return encodeObject("Laravel\\Reverb\\Application", props)
}

type phpProp struct {
	name  string
	value string // already-encoded PHP value
}

func encodeObject(class string, props []phpProp) string {
	var b strings.Builder
	fmt.Fprintf(&b, "O:%d:\"%s\":%d:{", len(class), class, len(props))
	for _, p := range props {
		// protected => "\0*\0<name>"
		key := "\x00*\x00" + p.name
		fmt.Fprintf(&b, "s:%d:\"%s\";", len(key), key)
		b.WriteString(p.value)
	}
	b.WriteString("}")
	return b.String()
}

func phpStr(s string) string {
	return fmt.Sprintf("s:%d:\"%s\";", len(s), s)
}

func phpInt(n int) string {
	return fmt.Sprintf("i:%d;", n)
}

func phpIntPtr(n *int) string {
	if n == nil {
		return "N;"
	}
	return phpInt(*n)
}

func phpBool(b bool) string {
	if b {
		return "b:1;"
	}
	return "b:0;"
}

func phpNull() string { return "N;" }

func phpStringList(items []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "a:%d:{", len(items))
	for i, s := range items {
		fmt.Fprintf(&b, "i:%d;%s", i, phpStr(s))
	}
	b.WriteString("}")
	return b.String()
}

func phpRateLimiting(rl *apps.RateLimiting) string {
	if rl == nil {
		return "N;"
	}
	return phpAnyMap(map[string]any{
		"enabled":            rl.Enabled,
		"max_attempts":       rl.MaxAttempts,
		"decay_seconds":      rl.DecaySeconds,
		"terminate_on_limit": rl.TerminateOnLimit,
	})
}

// phpAnyMap encodes a string-keyed map. PHP arrays preserve insertion order;
// Go maps don't, so callers that care should pass a stable ordering. For
// `options` and `rateLimiting`, Laravel itself doesn't depend on key order
// (unserialize reads them as an assoc array).
func phpAnyMap(m map[string]any) string {
	var b strings.Builder
	fmt.Fprintf(&b, "a:%d:{", len(m))
	for k, v := range m {
		b.WriteString(phpStr(k))
		b.WriteString(encodeValue(v))
	}
	b.WriteString("}")
	return b.String()
}

func encodeValue(v any) string {
	switch x := v.(type) {
	case nil:
		return phpNull()
	case bool:
		return phpBool(x)
	case int:
		return phpInt(x)
	case int64:
		return phpInt(int(x))
	case float64:
		if x == float64(int64(x)) {
			return phpInt(int(x))
		}
		return fmt.Sprintf("d:%s;", strconv.FormatFloat(x, 'f', -1, 64))
	case string:
		return phpStr(x)
	case []any:
		var b strings.Builder
		fmt.Fprintf(&b, "a:%d:{", len(x))
		for i, item := range x {
			fmt.Fprintf(&b, "i:%d;%s", i, encodeValue(item))
		}
		b.WriteString("}")
		return b.String()
	case map[string]any:
		return phpAnyMap(x)
	default:
		return phpNull()
	}
}

// --- decoder --------------------------------------------------------------

type phpDecoder struct {
	in  string
	pos int
}

// unmarshalApplicationID extracts just the `id` property out of a serialized
// Laravel\Reverb\Application. We don't reconstruct the whole Application —
// the receiver already has it in its local apps.Manager.
func unmarshalApplicationID(s string) (string, error) {
	d := &phpDecoder{in: s}
	v, err := d.readValue()
	if err != nil {
		return "", err
	}
	obj, ok := v.(phpObject)
	if !ok {
		return "", errors.New("phpserialize: not an object")
	}
	id, ok := obj.Props["id"].(string)
	if !ok {
		return "", errors.New("phpserialize: id property missing")
	}
	return id, nil
}

type phpObject struct {
	Class string
	Props map[string]any
}

func (d *phpDecoder) readValue() (any, error) {
	if d.pos >= len(d.in) {
		return nil, errors.New("phpserialize: unexpected end")
	}
	tag := d.in[d.pos]
	d.pos++
	switch tag {
	case 'N':
		return nil, d.expect(';')
	case 'b':
		if err := d.expect(':'); err != nil {
			return nil, err
		}
		v := d.in[d.pos] == '1'
		d.pos++
		return v, d.expect(';')
	case 'i':
		if err := d.expect(':'); err != nil {
			return nil, err
		}
		end := strings.IndexByte(d.in[d.pos:], ';')
		if end < 0 {
			return nil, errors.New("phpserialize: bad int")
		}
		n, err := strconv.ParseInt(d.in[d.pos:d.pos+end], 10, 64)
		d.pos += end + 1
		return int(n), err
	case 'd':
		if err := d.expect(':'); err != nil {
			return nil, err
		}
		end := strings.IndexByte(d.in[d.pos:], ';')
		f, err := strconv.ParseFloat(d.in[d.pos:d.pos+end], 64)
		d.pos += end + 1
		return f, err
	case 's':
		return d.readString()
	case 'a':
		return d.readArray()
	case 'O':
		return d.readObject()
	}
	return nil, fmt.Errorf("phpserialize: unknown tag %q at %d", tag, d.pos-1)
}

func (d *phpDecoder) expect(c byte) error {
	if d.pos >= len(d.in) || d.in[d.pos] != c {
		return fmt.Errorf("phpserialize: expected %q at %d", c, d.pos)
	}
	d.pos++
	return nil
}

// readString assumes the leading 's' has already been consumed.
func (d *phpDecoder) readString() (string, error) {
	if err := d.expect(':'); err != nil {
		return "", err
	}
	colon := strings.IndexByte(d.in[d.pos:], ':')
	if colon < 0 {
		return "", errors.New("phpserialize: bad string length")
	}
	n, err := strconv.Atoi(d.in[d.pos : d.pos+colon])
	if err != nil {
		return "", err
	}
	d.pos += colon + 1
	if err := d.expect('"'); err != nil {
		return "", err
	}
	if d.pos+n > len(d.in) {
		return "", errors.New("phpserialize: string runs past end")
	}
	s := d.in[d.pos : d.pos+n]
	d.pos += n
	if err := d.expect('"'); err != nil {
		return "", err
	}
	return s, d.expect(';')
}

func (d *phpDecoder) readArray() (any, error) {
	if err := d.expect(':'); err != nil {
		return nil, err
	}
	colon := strings.IndexByte(d.in[d.pos:], ':')
	count, err := strconv.Atoi(d.in[d.pos : d.pos+colon])
	if err != nil {
		return nil, err
	}
	d.pos += colon + 1
	if err := d.expect('{'); err != nil {
		return nil, err
	}
	out := make(map[string]any, count)
	for i := 0; i < count; i++ {
		k, err := d.readValue()
		if err != nil {
			return nil, err
		}
		v, err := d.readValue()
		if err != nil {
			return nil, err
		}
		out[fmt.Sprint(k)] = v
	}
	return out, d.expect('}')
}

func (d *phpDecoder) readObject() (any, error) {
	if err := d.expect(':'); err != nil {
		return nil, err
	}
	// class name length
	colon := strings.IndexByte(d.in[d.pos:], ':')
	nameLen, err := strconv.Atoi(d.in[d.pos : d.pos+colon])
	if err != nil {
		return nil, err
	}
	d.pos += colon + 1
	if err := d.expect('"'); err != nil {
		return nil, err
	}
	class := d.in[d.pos : d.pos+nameLen]
	d.pos += nameLen
	if err := d.expect('"'); err != nil {
		return nil, err
	}
	if err := d.expect(':'); err != nil {
		return nil, err
	}
	colon = strings.IndexByte(d.in[d.pos:], ':')
	propCount, err := strconv.Atoi(d.in[d.pos : d.pos+colon])
	if err != nil {
		return nil, err
	}
	d.pos += colon + 1
	if err := d.expect('{'); err != nil {
		return nil, err
	}
	props := make(map[string]any, propCount)
	for i := 0; i < propCount; i++ {
		// key is always a string
		if err := d.expect('s'); err != nil {
			return nil, err
		}
		k, err := d.readString()
		if err != nil {
			return nil, err
		}
		// Strip protected/private property prefix: "\0*\0name" or "\0Class\0name".
		if len(k) > 0 && k[0] == 0 {
			if idx := strings.IndexByte(k[1:], 0); idx >= 0 {
				k = k[idx+2:]
			}
		}
		v, err := d.readValue()
		if err != nil {
			return nil, err
		}
		props[k] = v
	}
	return phpObject{Class: class, Props: props}, d.expect('}')
}
