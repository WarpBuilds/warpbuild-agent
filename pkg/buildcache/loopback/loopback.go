// Package loopback holds what the HTTP caches on the VM's loopback address share.
package loopback

import (
	"net"
	"net/http"
	"strings"
)

const (
	Address   = "127.0.0.1"
	localhost = "localhost"
)

// Named reports whether a request names 127.0.0.1 or localhost, on any port. A web page that points its own name at
// 127.0.0.1 reaches a cache's port, but its requests name its own site.
func Named(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}

	return host == Address || strings.EqualFold(host, localhost)
}
