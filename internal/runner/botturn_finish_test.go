package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// finishServer answers a turn's finish calls with answer, and keeps their bodies.
func finishServer(t *testing.T, answer func(w http.ResponseWriter, body string)) (m *Manager, bodies, logs func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got, logged []string
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/api/bot-turns/"+botTurnRun+"/finish" ||
			r.Header.Get(runTokenHeader) != "irt_maple" || r.Header.Get(ContainerHeader) != "maple-box" {
			t.Errorf("finish call %s %v: %v", r.URL.Path, r.Header, err)
		}
		mu.Lock()
		got = append(got, string(b))
		mu.Unlock()
		answer(w, string(b))
	}))
	t.Cleanup(hs.Close)
	r := &run{st: state{RunID: botTurnRun, BotID: botOfTurn, Container: "maple-box"}}
	root := "irt_maple"
	r.root.Store(&root)
	m = &Manager{
		cfg: HostConfig{Logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, fmt.Sprintf(format, args...))
		}},
		api:  api{server: hs.URL, key: func() (string, error) { return "hk_test", nil }, client: hs.Client()},
		runs: map[string]*run{botTurnRun: r},
	}
	read := func(s *[]string) func() []string {
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(*s)
		}
	}
	return m, read(&got), read(&logged)
}

var placedFinish = BotTurnFinish{Answer: "The maple list is sorted.", ReplyIDs: []int64{41, 42}, RepliesBefore: 1, Error: "the lantern went out"}

const (
	placedBody   = `{"answer":"The maple list is sorted.","replyIds":[41,42],"repliesBefore":1,"error":"the lantern went out"}`
	unplacedBody = `{"answer":"The maple list is sorted.","error":"the lantern went out"}`
)

// A server rolled back to before replyIds and repliesBefore refuses them as unknown: the turn
// still ends, by a second call without them.
func TestFinishBotTurnFallsBackForAServerWithoutReplyPlaces(t *testing.T) {
	t.Parallel()
	m, bodies, logs := finishServer(t, func(w http.ResponseWriter, body string) {
		var old struct {
			Answer string `json:"answer"`
			Error  string `json:"error"`
		}
		dec := json.NewDecoder(strings.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&old); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
	if err := m.FinishBotTurn(t.Context(), botTurnRun, placedFinish); err != nil {
		t.Fatal(err)
	}
	if got := bodies(); !slices.Equal(got, []string{placedBody, unplacedBody}) {
		t.Errorf("finish calls %q", got)
	}
	if got := logs(); len(got) != 1 || !strings.Contains(got[0], botTurnRun) || !strings.Contains(got[0], "400") {
		t.Errorf("logged %q", got)
	}
}

func TestFinishBotTurnCallsOnceUnlessA400RefusesReplyPlaces(t *testing.T) {
	t.Parallel()
	unplaced := BotTurnFinish{Answer: placedFinish.Answer, Error: placedFinish.Error}
	for _, tc := range []struct {
		name   string
		status int
		finish BotTurnFinish
		want   []string
	}{
		{"accepted", http.StatusOK, placedFinish, []string{placedBody}},
		{"400 to both", http.StatusBadRequest, placedFinish, []string{placedBody, unplacedBody}},
		{"400 with no reply places to leave out", http.StatusBadRequest, unplaced, []string{unplacedBody}},
		{"401", http.StatusUnauthorized, placedFinish, []string{placedBody}},
		{"404", http.StatusNotFound, placedFinish, []string{placedBody}},
		{"409", http.StatusConflict, placedFinish, []string{placedBody}},
		{"422", http.StatusUnprocessableEntity, placedFinish, []string{placedBody}},
		{"500", http.StatusInternalServerError, placedFinish, []string{placedBody}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, bodies, logs := finishServer(t, func(w http.ResponseWriter, _ string) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{}`)
			})
			err := m.FinishBotTurn(t.Context(), botTurnRun, tc.finish)
			var ae *APIError
			if tc.status == http.StatusOK {
				if err != nil {
					t.Error(err)
				}
			} else if !errors.As(err, &ae) || ae.Status != tc.status {
				t.Errorf("error %v, want the server's %d", err, tc.status)
			}
			if got := bodies(); !slices.Equal(got, tc.want) {
				t.Errorf("finish calls %q, want %q", got, tc.want)
			}
			if got := logs(); len(got) != len(tc.want)-1 {
				t.Errorf("logged %q", got)
			}
		})
	}
}

// A server from before earlier refuses it, and still gets where the replies stand.
func TestFinishBotTurnFallsBackForAServerWithoutEarlierAnswers(t *testing.T) {
	t.Parallel()
	finish := placedFinish
	finish.Earlier = []EarlierAnswer{{Answer: "The oak list is sorted.", RepliesBefore: 1}}
	const all = `{"answer":"The maple list is sorted.","replyIds":[41,42],"repliesBefore":1,"earlier":[{"answer":"The oak list is sorted.","repliesBefore":1}],"error":"the lantern went out"}`
	for name, tc := range map[string]struct {
		takes string // the first body the server does not refuse
		want  []string
	}{
		"it takes earlier":      {all, []string{all}},
		"it takes reply places": {placedBody, []string{all, placedBody}},
		"it takes neither":      {unplacedBody, []string{all, placedBody, unplacedBody}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, bodies, logs := finishServer(t, func(w http.ResponseWriter, body string) {
				if body != tc.takes {
					w.WriteHeader(http.StatusBadRequest)
				}
				_, _ = io.WriteString(w, `{}`)
			})
			if err := m.FinishBotTurn(t.Context(), botTurnRun, finish); err != nil {
				t.Fatal(err)
			}
			if got := bodies(); !slices.Equal(got, tc.want) {
				t.Errorf("finish calls %q, want %q", got, tc.want)
			}
			if got := logs(); len(got) != len(tc.want)-1 {
				t.Errorf("logged %q", got)
			}
		})
	}
}

// A call that got no answer is not known to be refused, so it is not sent again.
func TestFinishBotTurnCallsOnceWhenTheConnectionBreaks(t *testing.T) {
	t.Parallel()
	m, bodies, _ := finishServer(t, func(http.ResponseWriter, string) { panic(http.ErrAbortHandler) })
	var ae *APIError
	if err := m.FinishBotTurn(t.Context(), botTurnRun, placedFinish); err == nil || errors.As(err, &ae) {
		t.Errorf("error %v, want a transport error", err)
	}
	if got := bodies(); !slices.Equal(got, []string{placedBody}) {
		t.Errorf("finish calls %q", got)
	}
}

// A server from before steered refuses it, and still gets the rest.
func TestFinishBotTurnFallsBackForAServerWithoutSteered(t *testing.T) {
	t.Parallel()
	finish := placedFinish
	finish.Steered = []string{"0123abcd-0000-4000-8000-0000000b0c01"}
	all := strings.TrimSuffix(placedBody, "}") + `,"steered":["0123abcd-0000-4000-8000-0000000b0c01"]}`
	for takes, want := range map[string][]string{all: {all}, placedBody: {all, placedBody}} {
		m, bodies, _ := finishServer(t, func(w http.ResponseWriter, body string) {
			if body != takes {
				w.WriteHeader(http.StatusBadRequest)
			}
			_, _ = io.WriteString(w, `{}`)
		})
		if err := m.FinishBotTurn(t.Context(), botTurnRun, finish); err != nil {
			t.Fatal(err)
		}
		if got := bodies(); !slices.Equal(got, want) {
			t.Errorf("finish calls %q, want %q", got, want)
		}
	}
}
