//go:build unix

package audit

import (
	"bufio"
	"encoding/json"
	"io"
)

func newLegacyReader(r io.Reader) *bufio.Reader { return bufio.NewReaderSize(r, 1<<16) }

func legacyUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
