package kubeletapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// LogOpts are the kubelet's container log options skiff honours. Others
// (sinceSeconds, timestamps, previous) are accepted and ignored.
type LogOpts struct {
	Tail       int // lines; -1 for all
	Follow     bool
	LimitBytes int64
}

// LogsFunc opens a container's log. ErrNotFound for an unknown pod or
// container.
type LogsFunc func(ctx context.Context, namespace, pod, container string, opts LogOpts) (io.ReadCloser, error)

// ErrNotFound is a pod or container this Mac doesn't run.
var ErrNotFound = errors.New("not found")

// handler is the kubelet API: /containerLogs/<ns>/<pod>/<container>, and
// the pages (metrics, the stats summary) at their exact paths. Everything
// else, exec, attach and port-forward among it, is 404.
//
// Callers hold a certificate from the cluster's client CA: the API server's
// kubelet client, which authorized the request first (pods/log for kubectl
// logs, nodes/proxy for /api/v1/nodes/<mac>/proxy/...). Nothing else can
// reach this listener, which is on loopback behind the k3s tunnel.
func handler(logs LogsFunc, pages map[string]http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := pages[r.URL.Path]; ok {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			h.ServeHTTP(w, r)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method != http.MethodGet || len(parts) != 4 || parts[0] != "containerLogs" || logs == nil {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		opts := LogOpts{Tail: -1}
		if v := q.Get("tailLines"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				http.Error(w, "bad tailLines", http.StatusBadRequest)
				return
			}
			opts.Tail = n
		}
		if v := q.Get("limitBytes"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 1 {
				http.Error(w, "bad limitBytes", http.StatusBadRequest)
				return
			}
			opts.LimitBytes = n
		}
		opts.Follow, _ = strconv.ParseBool(q.Get("follow"))
		rc, err := logs(r.Context(), parts[1], parts[2], parts[3], opts)
		if errors.Is(err, ErrNotFound) {
			http.NotFound(w, r)
			return
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rc.Close()
		var src io.Reader = rc
		if opts.LimitBytes > 0 {
			src = io.LimitReader(rc, opts.LimitBytes)
		}
		w.Header().Set("Content-Type", "text/plain")
		fw := flushWriter{w: w}
		if f, ok := w.(http.Flusher); ok {
			fw.f = f
		}
		_, _ = io.Copy(fw, src)
	})
}

type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}
