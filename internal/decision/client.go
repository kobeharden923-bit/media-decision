package decision

import (
	"net/http"
	"time"
)

var sharedHTTPClient = newSharedHTTPClient()

func newSharedHTTPClient() *http.Client {
	tr, ok := http.DefaultTransport.(*http.Transport)
	var rt *http.Transport
	if ok && tr != nil {
		rt = tr.Clone()
	} else {
		rt = &http.Transport{}
	}
	rt.MaxIdleConns = 64
	rt.MaxIdleConnsPerHost = 32
	rt.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: rt, Timeout: 180 * time.Second}
}

// SharedHTTPClient returns the process-wide high-concurrency HTTP client used
// by D1/OpenAI engines when no injected client is configured.
func SharedHTTPClient() *http.Client { return sharedHTTPClient }
