package apilimits

import (
	"container/list"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"nocobase.local/server/internal/apierror"
)

type window struct {
	host  string
	reset time.Time
	count int64
}
type counter struct {
	sync.Mutex
	byHost map[string]*window
	fifo   list.List
}

func (c *counter) retry(host string, l Limits, now time.Time) int64 {
	c.Lock()
	defer c.Unlock()
	for c.fifo.Len() > 0 {
		first := c.fifo.Front()
		w := first.Value.(*window)
		if now.Before(w.reset) {
			break
		}
		delete(c.byHost, w.host)
		c.fifo.Remove(first)
	}
	w := c.byHost[host]
	if w == nil {
		if c.fifo.Len() >= 100000 {
			first := c.fifo.Front()
			delete(c.byHost, first.Value.(*window).host)
			c.fifo.Remove(first)
		}
		w = &window{host: host, reset: now.Add(l.window)}
		c.fifo.PushBack(w)
		c.byHost[host] = w
	}
	if w.count >= l.max {
		return 1 + int64((w.reset.Sub(now)-1)/time.Second)
	}
	w.count++
	return 0
}

func (l Limits) Wrap(next http.Handler) http.Handler {
	if l.body > 0 {
		next = bodyLimit(next, l.body)
	}
	if l.timeout > 0 {
		next = deadline(next, l.timeout)
	}
	if l.max == 0 {
		return next
	}
	c := counter{byHost: map[string]*window{}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RemoteAddr != "" && r.URL.Path != "/api/healthz" {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			if retry := c.retry(host, l, time.Now()); retry > 0 {
				w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
				apierror.Write(w, r, apierror.New(apierror.Options{Status: apierror.ResourceExhausted, Domain: apierror.AppDomain, Reason: "RATE_LIMITED", Message: fmt.Sprintf("Too many requests: at most %d per %d ms. Retry after %d s.", l.max, l.window.Milliseconds(), retry), Metadata: map[string]any{"retryAfterSeconds": retry}}))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
