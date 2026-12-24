package audit

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ParseDevice converts a raw HTTP User-Agent string into a concise, plain-English browser and
// device label such as "Chrome on Mac" or "Safari on iPhone".
func ParseDevice(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return ""
	}
	if strings.Contains(ua, "IntelligenceAndroid/") {
		return "Intelligence Android app"
	}

	browser := ""
	switch {
	case strings.Contains(ua, "Edg/") || strings.Contains(ua, "EdgiOS/") || strings.Contains(ua, "EdgA/"):
		browser = "Edge"
	case strings.Contains(ua, "OPR/") || strings.Contains(ua, "Opera"):
		browser = "Opera"
	case strings.Contains(ua, "Firefox/") || strings.Contains(ua, "FxiOS/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/") || strings.Contains(ua, "CriOS/") || strings.Contains(ua, "Chromium/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	case strings.HasPrefix(ua, "curl/"):
		browser = "curl"
	case strings.HasPrefix(ua, "Go-http-client"):
		browser = "Go HTTP client"
	}

	osName := ""
	switch {
	case strings.Contains(ua, "iPhone"):
		osName = "iPhone"
	case strings.Contains(ua, "iPad"):
		osName = "iPad"
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "Macintosh") || strings.Contains(ua, "Mac OS X"):
		osName = "Mac"
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "CrOS"):
		osName = "Chromebook"
	case strings.Contains(ua, "Linux"):
		osName = "Linux"
	}

	switch {
	case browser != "" && osName != "":
		return browser + " on " + osName
	case browser != "":
		return browser
	case osName != "":
		return osName
	}
	if len(ua) > 80 {
		return strings.ToValidUTF8(ua[:80], "") // without the half of a character the cut may leave
	}
	return ua
}

// ClientAddr is the IP address r came from: the last X-Forwarded-For entry, which the reverse proxy
// in front of the server added itself (a caller can send any entries before it), else RemoteAddr.
// Returns "" if neither is a valid IP.
func ClientAddr(r *http.Request) string {
	if r == nil {
		return ""
	}
	if hops := r.Header.Values("X-Forwarded-For"); len(hops) > 0 {
		xff := hops[len(hops)-1]
		if ip := parseIP(xff[strings.LastIndex(xff, ",")+1:]); ip != "" {
			return ip
		}
	}
	return parseIP(r.RemoteAddr)
}

func parseIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}
