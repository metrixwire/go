package metrixwire

import (
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// visitorFromRequest collects who sent a request, as far as the request itself
// says: client IP, user agent, language, referrer and whatever location /
// connection hints a CDN or browser attached. Nothing is parsed here — the
// collector turns this into device, browser, location and network and drops
// the IP. Collected automatically; METRIXWIRE_VISITOR=off disables it.
func visitorFromRequest(r *http.Request) map[string]any {
	defer func() { recover() }()
	get := func(name string) string {
		v := strings.TrimSpace(r.Header.Get(name))
		if len(v) > 512 {
			v = v[:512]
		}
		return v
	}
	first := func(names ...string) string {
		for _, n := range names {
			if v := get(n); v != "" {
				return v
			}
		}
		return ""
	}
	num := func(v string) (float64, bool) {
		f, err := strconv.ParseFloat(v, 64)
		return f, err == nil
	}
	unq := func(v string) string {
		if d, err := url.QueryUnescape(v); err == nil {
			return d
		}
		return v
	}
	trim := func(v string) string { return strings.Trim(v, `"`) }

	ip := first("cf-connecting-ip", "true-client-ip", "x-real-ip", "fly-client-ip", "fastly-client-ip", "x-client-ip")
	if ip == "" {
		ip = get("x-forwarded-for")
	}
	if ip == "" {
		ip = r.RemoteAddr
		if host, _, err := net.SplitHostPort(ip); err == nil {
			ip = host
		}
	}
	if i := strings.IndexByte(ip, ','); i >= 0 {
		ip = ip[:i]
	}
	ip = strings.TrimSpace(ip)
	ua := get("user-agent")
	if ip == "" && ua == "" {
		return nil
	}

	v := map[string]any{}
	set := func(k, val string) {
		if val != "" {
			v[k] = val
		}
	}
	set("ip", ip)
	set("ua", ua)
	set("acceptLanguage", get("accept-language"))
	set("referer", get("referer"))
	if r.TLS != nil || strings.HasPrefix(strings.ToLower(get("x-forwarded-proto")), "https") {
		v["secure"] = true
	} else if get("x-forwarded-proto") != "" {
		v["secure"] = false
	}
	if r.ProtoMajor > 0 {
		set("httpVersion", strconv.Itoa(r.ProtoMajor)+"."+strconv.Itoa(r.ProtoMinor))
	}
	if get("dnt") == "1" {
		v["dnt"] = true
	}
	if get("save-data") == "on" {
		v["saveData"] = true
	}
	set("country", first("cf-ipcountry", "cloudfront-viewer-country", "x-vercel-ip-country", "x-country-code", "x-appengine-country"))
	set("region", unq(first("cf-region", "cloudfront-viewer-country-region-name", "x-vercel-ip-country-region", "x-appengine-region")))
	set("city", unq(first("cf-ipcity", "cloudfront-viewer-city", "x-vercel-ip-city", "x-appengine-city")))
	set("timezone", first("cf-timezone", "cloudfront-viewer-time-zone", "x-vercel-ip-timezone"))
	if f, ok := num(first("cf-iplatitude", "cloudfront-viewer-latitude", "x-vercel-ip-latitude")); ok {
		v["latitude"] = f
	}
	if f, ok := num(first("cf-iplongitude", "cloudfront-viewer-longitude", "x-vercel-ip-longitude")); ok {
		v["longitude"] = f
	}
	conn := map[string]any{}
	if t := first("ect"); t != "" {
		conn["type"] = t
	}
	if f, ok := num(first("downlink")); ok {
		conn["downlink"] = f
	}
	if f, ok := num(first("rtt")); ok {
		conn["rtt"] = f
	}
	if len(conn) > 0 {
		v["connection"] = conn
	}
	hints := map[string]any{}
	if m := trim(first("sec-ch-ua-model")); m != "" {
		hints["model"] = m
	}
	if p := trim(first("sec-ch-ua-platform")); p != "" {
		hints["platform"] = p
	}
	if p := trim(first("sec-ch-ua-platform-version")); p != "" {
		hints["platformVersion"] = p
	}
	switch get("sec-ch-ua-mobile") {
	case "?1":
		hints["mobile"] = true
	case "?0":
		hints["mobile"] = false
	}
	if len(hints) > 0 {
		v["hints"] = hints
	}
	return v
}
