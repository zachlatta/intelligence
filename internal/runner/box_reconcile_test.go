package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

type boxProbe struct {
	*shellEngine
	exited bool
	err    error
}

func (p boxProbe) Running(context.Context, string) (bool, error) {
	return !p.exited && p.err == nil, p.err
}

type boxReports []string

func (reports *boxReports) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/api/boxes/report" {
		var rep boxwire.Report
		body, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		defer body.Close()
		if err := json.NewDecoder(body).Decode(&rep); err != nil {
			return nil, err
		}
		*reports = append(*reports, rep.Phase)
	}
	return http.DefaultTransport.RoundTrip(r)
}
func TestBoxReconcile(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"/heartbeat", "/credentials", "/gateway-tokens", "docker", "ready"} {
		for _, status := range []int{500, 504, 429, 401, 403, 404, 409} {
			refused := status < 429
			if (endpoint == "docker" || endpoint == "ready") && status != 500 && status != 404 {
				continue
			}
			t.Run(strings.TrimPrefix(endpoint, "/")+strconv.Itoa(status), func(t *testing.T) {
				var reports boxReports
				g := newShellRig(t, func(cfg *HostConfig) { cfg.Client = &http.Client{Transport: &reports} })
				h := g.m.PersonalBoxes()
				defer h.Close()
				a := boxwire.Assignment{ID: testShell, Session: testRun, Generation: 1, Image: shellImage + strings.Repeat("1", 64), Providers: []string{"claude", "codex"}, Phase: "starting"}
				if err := h.Start(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				a.Phase = "running"
				switch endpoint {
				case "ready", "docker":
					if endpoint == "ready" {
						a.Phase = "starting"
					}
					probe := boxProbe{shellEngine: g.eng, exited: refused}
					if !refused {
						probe.err = context.DeadlineExceeded
					}
					g.m.cfg.Engine = probe
				case "/credentials", "/gateway-tokens":
					h.Close() // simulate a host restart with the guest still alive
					g.set(endpoint, status)
				default:
					g.set(endpoint, status)
				}
				h.Reconcile(t.Context(), a)
				if refused {
					if !slices.Equal(reports, []string{"failed"}) {
						t.Fatalf("definitive loss: %v", reports)
					}
					return
				}
				if len(reports) != 0 {
					t.Errorf("transient failure reported %v", reports)
				}
				g.set(endpoint, 0)
				g.m.cfg.Engine = g.eng
				a.Phase = "running"
				h.Reconcile(t.Context(), a)
				if !slices.Equal(reports, []string{"running"}) {
					t.Fatalf("next tick: %v", reports)
				}
			})
		}
	}
}
