// Package logtest lets tests check what is logged with zerolog.
package logtest

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
)

// Buffer collects what zerolog logs to it. Loggers may write to it from
// several goroutines, like a server does, which logs from the goroutines
// that serve requests.
type Buffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write implements io.Writer.
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

// Messages returns the messages that were logged to b, with their fields,
// and empties b.
func (b *Buffer) Messages(t testing.TB) []map[string]any {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.buf.Reset()

	return Messages(t, &b.buf)
}

// Capture makes zerolog's global logger log to the returned buffer, without
// the time, until the test ends.
func Capture(t testing.TB) *Buffer {
	t.Helper()

	buf := new(Buffer)

	orig := log.Logger
	log.Logger = zerolog.New(buf)
	t.Cleanup(func() { log.Logger = orig })

	return buf
}

// Messages returns the messages, with their fields, that zerolog logged as
// JSON and that are read from r.
func Messages(t testing.TB, r io.Reader) []map[string]any {
	t.Helper()

	var messages []map[string]any

	for dec := json.NewDecoder(r); dec.More(); {
		var m map[string]any
		require.NoError(t, dec.Decode(&m))
		messages = append(messages, m)
	}

	return messages
}
