package answerretry

import (
	"bytes"
	"net/http"
)

// recorder buffers a handler's response so a retry cannot leak a partial answer
// to the client. It implements http.ResponseWriter and http.Flusher.
type recorder struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newRecorder() *recorder {
	return &recorder{header: make(http.Header)}
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}

// Flush is a no-op: the client sees the bytes only once the winner is chosen.
func (r *recorder) Flush() {}

// flushTo replays the buffered response onto the real writer.
func (r *recorder) flushTo(w http.ResponseWriter, req *http.Request) {
	for k, vals := range r.header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	status := r.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(r.body.Bytes())
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	_ = req
}
