package api

import (
	"net"
	"net/http"
	"strings"
)

// Client address resolution. PicLite usually listens on a private address and
// has no proxy in front of it, so the peer address is the visitor. When it does
// sit behind one, that proxy's address is the only one worth believing: it is
// the only party that can append to X-Forwarded-For honestly. Anyone can send
// the header themselves, so it is consulted only when the peer is a configured
// trusted proxy, and then read right-to-left so a visitor-chosen prefix cannot
// win.

// parseTrustedProxies turns config values into networks. A bare address counts
// as a single host. Unparsable values are ignored rather than fatal: a typo in
// one entry must not silently make every other proxy's header trusted, and it
// must not stop the server from starting.
func parseTrustedProxies(values []string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if _, network, err := net.ParseCIDR(value); err == nil {
			out = append(out, network)
			continue
		}
		if ip := net.ParseIP(value); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return out
}

// trustedProxy reports whether ip is one of the configured proxies.
func (h *Handler) trustedProxy(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, network := range h.trustedProxies {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP returns the visitor's address, or nil when the request has none.
func (h *Handler) clientIP(r *http.Request) net.IP {
	peer := hostIP(r.RemoteAddr)
	if !h.trustedProxy(peer) {
		return peer
	}
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		parts := strings.Split(forwarded, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(parts[i]))
			if ip == nil {
				continue
			}
			// Proxies between us and this entry wrote it; keep walking left.
			if h.trustedProxy(ip) {
				continue
			}
			return ip
		}
	}
	if real := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); real != nil {
		return real
	}
	return peer
}

// hostIP parses a RemoteAddr-style value, with or without a port.
func hostIP(raw string) net.IP {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return net.ParseIP(host)
	}
	return net.ParseIP(raw)
}

// isLANRequest reports whether the visitor sits on a private RFC1918 LAN, which
// is what decides between the split-horizon stream bases.
func (h *Handler) isLANRequest(r *http.Request) bool {
	ip4 := h.clientIP(r).To4()
	if ip4 == nil {
		return false
	}
	// Private LAN ranges 192.168.0.0/16 and 10.0.0.0/8. CGNAT (100.64.0.0/10)
	// and loopback are deliberately not treated as LAN.
	return (ip4[0] == 192 && ip4[1] == 168) || ip4[0] == 10
}
