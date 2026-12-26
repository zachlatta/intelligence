package gateway

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Generation kinds, as gateway_requests.generation_kind stores them (README, Agent API gateway,
// Which agent made a call). A record with none ("") is one this gateway did not classify (any
// request but a run's Cloud Code streamGenerateContent), or one an older gateway wrote or spooled:
// it is stored as unrecorded.
const (
	GenerationAgent        = "agent"        // an agent turn (agy's print mode or ACP): client_session is its native session
	GenerationCheckpoint   = "checkpoint"   // agy's own checkpoint call: no agent session, its charge is unassigned
	GenerationUnclassified = "unclassified" // a generation request whose id and type did not agree exactly: nothing is kept
)

// googleGenerationPath is the only Cloud Code RPC classified by request label.
// Both streaming and non-streaming calls are metered from their responses.
const googleGenerationPath = "/v1internal:streamGenerateContent"

// maxRequestIDField bounds the raw requestId (quotes included) the classifier reads: an agent
// id is 128 bytes, so anything far past it is refused before any pattern runs.
const maxRequestIDField = 192

var (
	// agy's agent calls: agent/<native session>/<milliseconds>/<request UUID>/<index>. Only the
	// native session is ever kept.
	agentRequestIDRE = regexp.MustCompile(`^agent/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/[1-9][0-9]{0,15}/` +
		`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/(?:0|[1-9][0-9]{0,5})$`)
	// agy's checkpoint calls: checkpoint/<request UUID>, no session.
	checkpointRequestIDRE = regexp.MustCompile(`^checkpoint/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// plainJSONString is a JSON string with no escapes, of the characters an id can hold: an
	// escaped or percent-encoded id is refused, never decoded.
	plainJSONString = regexp.MustCompile(`^"[0-9a-z/-]+"$`)
)

// classifiesGeneration says whether a request is one the provider classifies: the Cloud Code
// route's streamGenerateContent, never another RPC or an intercepted host.
func (p *Provider) classifiesGeneration(method, rest string) bool {
	if !p.generation || method != http.MethodPost {
		return false
	}
	path, _, _ := strings.Cut(rest, "?")
	return path == googleGenerationPath
}

// classifyGoogleGeneration reads agy's own label of a streamGenerateContent call from its body:
// the top-level requestId and requestType. It is the guest's say-so: it never authenticates an
// agent and never changes routing, and the views keep what it gives as guest_reported evidence
// only. body is the replay buffer's copy (replayable false: the body was past it, and is not
// read). It answers:
//
//   - agent and the native session, when requestType is exactly "agent" and requestId is exactly
//     agent/<native UUID>/<milliseconds>/<request UUID>/<index>;
//   - checkpoint and no session, when requestType is exactly "checkpoint" and requestId is exactly
//     checkpoint/<request UUID>;
//   - unclassified otherwise: an encoded body, a body that is not valid UTF-8 and exactly one JSON
//     object, an escaped, repeated, overlong or excess top-level key, a requestId or requestType
//     key in another case or in snake_case (request_id, request_type, in any case), an escaped,
//     oversized or other-shaped value, or an id and type that disagree.
//
// The nested request.sessionId (a number agy sends) is unrelated and never read. Nothing of the
// request id but the native UUID is returned, so no request UUID, prompt or body text can reach a
// record, a log, the spool or a row.
func classifyGoogleGeneration(h http.Header, body []byte, replayable bool) (kind, session string) {
	if !replayable {
		return GenerationUnclassified, ""
	}
	for _, enc := range h.Values("Content-Encoding") {
		if e := strings.TrimSpace(enc); e != "" && !strings.EqualFold(e, "identity") {
			return GenerationUnclassified, ""
		}
	}
	id, typ, ok := generationLabel(body)
	if !ok {
		return GenerationUnclassified, ""
	}
	switch typ {
	case `"agent"`:
		if m := agentRequestIDRE.FindStringSubmatch(strings.Trim(id, `"`)); m != nil {
			return GenerationAgent, m[1]
		}
	case `"checkpoint"`:
		if checkpointRequestIDRE.MatchString(strings.Trim(id, `"`)) {
			return GenerationCheckpoint, ""
		}
	}
	return GenerationUnclassified, ""
}

// Bounds on what the label scanner reads before it gives up (unclassified): top-level keys, a
// key's length, and how deep a value nests.
const (
	maxLabelKeys  = 64
	maxLabelKey   = 64
	maxLabelDepth = 128
)

// generationLabel is body's raw requestId and requestType, each a plain JSON string (quotes
// included), when body is valid UTF-8 and exactly one JSON object whose top-level keys are plain
// (no escapes), distinct, at most maxLabelKeys of at most maxLabelKey bytes, and hold each of the
// two exactly once, in exactly that case. It scans body in place: values are skipped and checked
// without being copied, so a long prompt costs no allocation, only a pass.
func generationLabel(body []byte) (id, typ string, ok bool) {
	if !utf8.Valid(body) {
		return "", "", false
	}
	s := labelScanner{b: body}
	if !s.byte('{') {
		return "", "", false
	}
	var keys [maxLabelKeys][]byte
	n := 0
	var rawID, rawType []byte
	if !s.peek('}') {
		for {
			key, plain := s.str()
			if !plain || len(key) == 0 || len(key) > maxLabelKey || n == maxLabelKeys {
				return "", "", false
			}
			for _, k := range keys[:n] {
				if bytes.Equal(k, key) {
					return "", "", false
				}
			}
			keys[n] = key
			n++
			if !s.byte(':') {
				return "", "", false
			}
			switch {
			case string(key) == "requestId", string(key) == "requestType":
				s.ws()
				from := s.i
				v, plain := s.str()
				if !plain || len(v) > maxRequestIDField {
					return "", "", false
				}
				if string(key) == "requestId" {
					rawID = s.b[from:s.i]
				} else {
					rawType = s.b[from:s.i]
				}
			case labelAlias(key):
				return "", "", false // another spelling of either: which one upstream reads is ambiguous
			default:
				if !s.value(0) {
					return "", "", false
				}
			}
			if s.byte(',') {
				continue
			}
			break
		}
	}
	if !s.byte('}') {
		return "", "", false
	}
	s.ws()
	if s.i != len(s.b) || rawID == nil || rawType == nil {
		return "", "", false // anything after the object, or a label missing
	}
	if !plainJSONString.Match(rawID) || !plainJSONString.Match(rawType) {
		return "", "", false
	}
	return string(rawID), string(rawType), true
}

// labelAlias says whether key is another spelling of requestId or requestType that upstream's
// JSON reading may take for it: any letter case, camelCase or snake_case (request_id,
// REQUEST_TYPE). Only the exact camelCase keys are labels; an alias beside or instead of them makes
// the call unclassified.
func labelAlias(key []byte) bool {
	return bytes.EqualFold(key, []byte("requestId")) || bytes.EqualFold(key, []byte("requestType")) ||
		bytes.EqualFold(key, []byte("request_id")) || bytes.EqualFold(key, []byte("request_type"))
}

// labelScanner walks a JSON text in place (RFC 8259), checking it without building anything.
type labelScanner struct {
	b []byte
	i int
}

func (s *labelScanner) ws() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

// byte consumes c after any whitespace.
func (s *labelScanner) byte(c byte) bool {
	s.ws()
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

func (s *labelScanner) peek(c byte) bool {
	s.ws()
	return s.i < len(s.b) && s.b[s.i] == c
}

// str consumes a string after any whitespace and returns its raw content (between the quotes)
// and whether it had no escapes; a string that is not valid JSON gives ok false via raw nil.
func (s *labelScanner) str() (raw []byte, plain bool) {
	s.ws()
	if s.i >= len(s.b) || s.b[s.i] != '"' {
		return nil, false
	}
	s.i++
	from := s.i
	plain = true
	for s.i < len(s.b) {
		c := s.b[s.i]
		switch {
		case c == '"':
			raw = s.b[from:s.i]
			s.i++
			return raw, plain
		case c < 0x20:
			return nil, false
		case c == '\\':
			plain = false
			if s.i+1 >= len(s.b) {
				return nil, false
			}
			switch s.b[s.i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				s.i += 2
			case 'u':
				if s.i+6 > len(s.b) {
					return nil, false
				}
				for _, h := range s.b[s.i+2 : s.i+6] {
					if !isHex(h) {
						return nil, false
					}
				}
				s.i += 6
			default:
				return nil, false
			}
		default:
			s.i++
		}
	}
	return nil, false
}

func isHex(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F' }

// value skips one JSON value after any whitespace, checking it.
func (s *labelScanner) value(depth int) bool {
	if depth > maxLabelDepth {
		return false
	}
	s.ws()
	if s.i >= len(s.b) {
		return false
	}
	switch c := s.b[s.i]; {
	case c == '"':
		raw, _ := s.str()
		return raw != nil
	case c == '{':
		s.i++
		if s.byte('}') {
			return true
		}
		for {
			if k, _ := s.str(); k == nil || !s.byte(':') || !s.value(depth+1) {
				return false
			}
			if s.byte(',') {
				continue
			}
			return s.byte('}')
		}
	case c == '[':
		s.i++
		if s.byte(']') {
			return true
		}
		for {
			if !s.value(depth + 1) {
				return false
			}
			if s.byte(',') {
				continue
			}
			return s.byte(']')
		}
	case c == 't':
		return s.literal("true")
	case c == 'f':
		return s.literal("false")
	case c == 'n':
		return s.literal("null")
	default:
		return s.number()
	}
}

func (s *labelScanner) literal(w string) bool {
	if len(s.b)-s.i < len(w) || string(s.b[s.i:s.i+len(w)]) != w {
		return false
	}
	s.i += len(w)
	return true
}

// number skips a JSON number: -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func (s *labelScanner) number() bool {
	digits := func() int {
		n := 0
		for s.i < len(s.b) && '0' <= s.b[s.i] && s.b[s.i] <= '9' {
			s.i++
			n++
		}
		return n
	}
	if s.i < len(s.b) && s.b[s.i] == '-' {
		s.i++
	}
	if s.i < len(s.b) && s.b[s.i] == '0' {
		s.i++
	} else if digits() == 0 {
		return false
	}
	if s.i < len(s.b) && s.b[s.i] == '.' {
		s.i++
		if digits() == 0 {
			return false
		}
	}
	if s.i < len(s.b) && (s.b[s.i] == 'e' || s.b[s.i] == 'E') {
		s.i++
		if s.i < len(s.b) && (s.b[s.i] == '+' || s.b[s.i] == '-') {
			s.i++
		}
		if digits() == 0 {
			return false
		}
	}
	return true
}

// classifyGeneration sets rec's generation kind and session from a run's generation request. It
// is called only with the routed path's replay buffer, and only for a run's token: a run-less
// token's calls, and every other request, keep the gateway's earlier record.
func classifyGeneration(prov *Provider, r *http.Request, rest string, runID string, body []byte, replayable bool, rec *Record) {
	if runID == "" || !prov.classifiesGeneration(r.Method, rest) {
		return
	}
	kind, session := classifyGoogleGeneration(r.Header, body, replayable)
	rec.Generation = kind
	switch kind {
	case GenerationAgent:
		rec.ClientSession, rec.ClientSessionState = session, SessionUUID
	case GenerationCheckpoint:
		rec.ClientSession, rec.ClientSessionState = "", SessionAbsent
	default:
		rec.ClientSession, rec.ClientSessionState = "", SessionMalformed
	}
}
