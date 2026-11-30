package ollama

import (
	"bufio"
	"io"
	"strings"
)

// maxEventLine bounds one SSE line. A chunk carries a few tokens, so 1 MiB only stops
// a broken or hostile upstream from growing the buffer without limit.
const maxEventLine = 1 << 20

// sseReader reads the data lines of an OpenAI-style event stream. Such streams put each
// event in a single "data:" line, so multi-line events are not joined. It knows nothing
// about Ollama: Stage 5 can move it to a shared OpenAI-compatible adapter.
type sseReader struct {
	sc *bufio.Scanner
}

func newSSEReader(r io.Reader) *sseReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxEventLine)
	return &sseReader{sc: sc}
}

// next returns the payload of the next data line, skipping comments, other fields and
// blank lines. It returns io.EOF when the body ends.
func (r *sseReader) next() (string, error) {
	for r.sc.Scan() {
		v, ok := strings.CutPrefix(r.sc.Text(), "data:")
		if !ok {
			continue
		}
		// The SSE format strips exactly one leading space from the value.
		return strings.TrimPrefix(v, " "), nil
	}
	if err := r.sc.Err(); err != nil {
		return "", err //nolint:wrapcheck // the caller wraps it as a broken stream
	}
	return "", io.EOF
}
