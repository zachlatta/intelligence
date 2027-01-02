package gateway

import (
	"net"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// upstreamLimits are how long the gateway stays on an upstream connection that went silent. A
// network that drops for a moment can leave a connection dead with no reset: Linux then
// retransmits for about 15 minutes, and every request multiplexed on it hangs as long. None of the
// limits looks at the response, so a model may think for as long as it likes: a live peer answers
// pings and keepalive probes, and acknowledges bytes, while it has nothing to say.
type upstreamLimits struct {
	// An HTTP/2 connection that brings no frame for sendPing is sent a PING, and closed when
	// pingWait goes by without the answer.
	sendPing, pingWait time.Duration
	// unacked is the longest that sent bytes stay unacknowledged (TCP_USER_TIMEOUT, Linux only).
	// Linux counts a peer that is there but takes no more bytes as well. It also ends the
	// keepalive's wait, in place of the probe count.
	unacked time.Duration
	// keepAlive finds a dead connection that only waits to read and has no PING: HTTP/1.1, a
	// WebSocket or a tunnel.
	keepAlive net.KeepAliveConfig
}

var (
	// providerLimits are for what the gateway itself sends requests to: dead within 30 seconds.
	providerLimits = upstreamLimits{sendPing: 15 * time.Second, pingWait: 10 * time.Second, unacked: 30 * time.Second,
		keepAlive: net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3}}
	// tunnelLimits are for CONNECT tunnels, whose far end may be anything and may stop reading for
	// a while with good reason.
	tunnelLimits = upstreamLimits{unacked: 2 * time.Minute, keepAlive: providerLimits.keepAlive}
)

// dialer connects within timeout (zero: as long as its context allows).
func (l upstreamLimits) dialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, KeepAliveConfig: l.keepAlive, Control: limitUnacked(l.unacked)}
}

// transport is a new transport with the limits and no proxy: the gateway is the egress.
func (l upstreamLimits) transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = l.dialer(30 * time.Second).DialContext
	t.ForceAttemptHTTP2 = true // a dialer of one's own turns it off otherwise
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: l.sendPing, PingTimeout: l.pingWait}
	return t
}

// noRedirectClient sends one short request and never follows a redirect, so a credential goes
// only to the endpoint named.
func noRedirectClient(rt http.RoundTripper) *http.Client {
	return &http.Client{Transport: rt, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// loginRefresher refreshes the broker's logins over the gateway's own transport: on the default
// one, a dead connection to a token endpoint would fail every refresh until the kernel gave it up.
func loginRefresher(pool *pgxpool.Pool, box *secretbox.Box, getenv func(string) string) *subbroker.Broker {
	return &subbroker.Broker{DB: pool, Box: box, Endpoints: subbroker.DefaultEndpoints(getenv),
		HTTP: noRedirectClient(providerLimits.transport())}
}
