package serviceexposure

import (
	"net"
	"strings"
)

// Backend is one Ingress backend reached through NodePorts.
type Backend struct {
	Name    string   `json:"name"`              // namespace/service:port, for errors and logs
	Targets []string `json:"targets"`           // nodeIP:nodePort on Ready nodes
	Problem string   `json:"problem,omitempty"` // non-empty: answer 503 with this text
}

// PathRule maps one Ingress path to its backend.
type PathRule struct {
	Path    string  `json:"path"`
	Exact   bool    `json:"exact"` // false means Prefix, also for ImplementationSpecific
	Backend Backend `json:"backend"`
}

// HostRule groups the paths of one Ingress host; "" matches any host, "*.x" one extra label.
type HostRule struct {
	Host  string     `json:"host"`
	Paths []PathRule `json:"paths"`
}

// Routes is the routing table of one Ingress load balancer.
type Routes struct {
	Hosts   []HostRule `json:"hosts"`
	Default *Backend   `json:"default,omitempty"`
}

// Match picks the backend for a request: exact host, then wildcard, then any host;
// within that host an Exact path, then the longest element-wise prefix.
func (r Routes) Match(host, path string) (Backend, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	if rule := r.hostRule(host); rule != nil {
		if b, ok := rule.match(path); ok {
			return b, true
		}
	}
	if r.Default != nil {
		return *r.Default, true
	}
	return Backend{}, false
}

func (r Routes) hostRule(host string) *HostRule {
	var wildcard, catchAll *HostRule
	for i := range r.Hosts {
		rule := &r.Hosts[i]
		pattern := strings.ToLower(rule.Host)
		switch {
		case pattern == host:
			return rule
		case pattern == "":
			if catchAll == nil {
				catchAll = rule
			}
		case strings.HasPrefix(pattern, "*."):
			label, rest, found := strings.Cut(host, ".")
			if wildcard == nil && found && label != "" && rest == pattern[2:] {
				wildcard = rule
			}
		}
	}
	if wildcard != nil {
		return wildcard
	}
	return catchAll
}

func (h *HostRule) match(path string) (Backend, bool) {
	best := -1
	for i, p := range h.Paths {
		if p.Exact {
			if p.Path == path {
				return p.Backend, true
			}
			continue
		}
		if prefixMatches(p.Path, path) && (best < 0 || len(p.Path) > len(h.Paths[best].Path)) {
			best = i
		}
	}
	if best < 0 {
		return Backend{}, false
	}
	return h.Paths[best].Backend, true
}

// prefixMatches compares path elements, so /foo matches /foo/bar but not /foobar.
func prefixMatches(prefix, path string) bool {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return true
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}
