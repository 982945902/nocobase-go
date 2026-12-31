package authentication

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
)

func (s *Service) ClientAddress(r *http.Request) string {
	return s.options.clientAddress(r)
}

// NewClientAddress resolves a peer-anchored address with the host's trusted proxy policy.
// Unknown, malformed and unresolvable addresses share the anonymous bucket.
func NewClientAddress(advanced map[string]any) (func(*http.Request) string, error) {
	options := mapValue(advanced, "ipAddress")
	disabled, _ := options["disableIpTracking"].(bool)
	headers := stringsFrom(options["ipAddressHeaders"])
	if headers == nil {
		headers = []string{"x-forwarded-for"}
	}
	bits := 64
	switch value := options["ipv6Subnet"].(type) {
	case int:
		bits = value
	case float64:
		bits = int(value)
	}
	bits = max(0, min(128, bits))
	var trusted []netip.Prefix
	var invalid []string
	for _, value := range stringsFrom(options["trustedProxies"]) {
		address, prefix, subnet := strings.Cut(value, "/")
		ip, err := netip.ParseAddr(address)
		ip = ip.Unmap()
		n := ip.BitLen()
		if subnet {
			length, parseErr := strconv.ParseUint(prefix, 10, 8)
			if parseErr != nil || int(length) > n {
				invalid = append(invalid, value)
				continue
			}
			n = int(length)
		}
		if err != nil || ip.Zone() != "" {
			invalid = append(invalid, value)
			continue
		}
		trusted = append(trusted, netip.PrefixFrom(ip, n))
	}
	if len(invalid) != 0 {
		return nil, fmt.Errorf("auth.advanced.ipAddress.trustedProxies accepts only IP addresses and CIDR ranges: %s.", strings.Join(invalid, ", "))
	}
	isProxy := func(ip netip.Addr) bool {
		for _, proxy := range trusted {
			if proxy.Contains(ip) {
				return true
			}
		}
		return false
	}
	normalized := func(ip netip.Addr) string {
		if ip.Is6() {
			return netip.PrefixFrom(ip, bits).Masked().Addr().StringExpanded()
		}
		return ip.String()
	}
	return func(r *http.Request) string {
		if disabled || len(headers) == 0 {
			return ""
		}
		value := r.RemoteAddr
		if host, _, err := net.SplitHostPort(value); err == nil {
			value = host
		}
		peer, err := netip.ParseAddr(value)
		if err != nil || peer.Zone() != "" {
			return ""
		}
		peer = peer.Unmap()
		if !isProxy(peer) {
			return normalized(peer)
		}
		for _, header := range headers {
			chain := strings.Split(strings.Join(r.Header.Values(header), ","), ",")
			for i := len(chain) - 1; i >= 0; i-- {
				value := strings.TrimSpace(chain[i])
				if value == "" {
					continue
				}
				address, err := netip.ParseAddr(value)
				if err != nil || address.Zone() != "" {
					break
				}
				address = address.Unmap()
				if !isProxy(address) {
					return normalized(address)
				}
			}
		}
		return ""
	}, nil
}

func stringsFrom(value any) []string {
	switch values := value.(type) {
	case []string:
		return values
	case []any:
		result := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}
