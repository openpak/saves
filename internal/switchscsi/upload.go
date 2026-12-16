package switchscsi

import (
	"bytes"
	"io"
	"net/http"
	"time"
)

// Bound the wait for the next bytes, not total transfer time. Clear the
// deadline between reads so a slow remote backend does not time out a client.
type uploadReader struct {
	body       io.Reader
	controller *http.ResponseController
	idle       time.Duration
	received   int64
}

func (r *uploadReader) Read(p []byte) (int, error) {
	armed := r.controller.SetReadDeadline(time.Now().Add(r.idle)) == nil
	n, err := r.body.Read(p)
	// After a timeout the server must not wait to drain a stalled body.
	if armed && (err == nil || err == io.EOF) {
		_ = r.controller.SetReadDeadline(time.Time{})
	}
	r.received += int64(n)
	return n, err
}

// One standard partition plus compression and framing overhead. Larger
// requests keep streaming. Never retain more than eight staging buffers.
const stageLimit = partitionBytes + 1<<20

var uploadSlots = make(chan struct{}, 8)

func stageUpload(r io.Reader, size int64) (io.Reader, error) {
	if size < 0 || size > stageLimit {
		return r, nil
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	return bytes.NewReader(data), nil
}
