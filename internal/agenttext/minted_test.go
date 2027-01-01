package agenttext

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// minted are the prefixes of the secrets this code mints, or has PDW mint for a run, and what each is.
var minted = map[string]string{
	"ibk_":   "host key",
	"ibak_":  "bot device alert key",
	"imcp_":  "MCP key",
	"iwfk_":  "workflow API key",
	"isql_":  "read-only SQL token",
	"iapt_":  "agent approval token",
	"iaptc_": "claim secret of an agent approval token",
	"ihp_":   "host PDW key",
	"irt_":   "run credential",
	"igt_":   "gateway token",
	"pdw_":   "PDW access token",
	"v1.":    "presigned embed token",
	"b1.":    "presigned panel token in Bots",
	"m1.":    "presigned panel token over MCP",
	"p1.":    "review panel's browser proof",
}

// notSecrets are strings of the same shape in the code that start no secret of ours.
var notSecrets = map[string]string{
	"sched_": "a kernel tracepoint", "draft_": "a Paseo creation key", "group_": "a model group's token",
	"land_": "a run event's kind", "run_": "a firewall chain", "server_": "an audit summary field", "devbox_": "an audited limit's id", "secret_": "a table's name",
	"tmpl_": "a test database", "ro_": "a test role", "_": "a separator",
	"ghp_": "GitHub's", "gho_": "GitHub's", "ghu_": "GitHub's", "ghs_": "GitHub's", "ghr_": "GitHub's", "github_pat_": "GitHub's",
	"npm_": "npm's", "hf_": "Hugging Face's", "gsk_": "Groq's", "re_": "Resend's", "whsec_": "Stripe's", "lin_api_": "Linear's",
	"mcp__": "an MCP tool's name", "mcp__outliner__": "an MCP tool's name", "skills__": "a PDW tool's name",
	"s_": "a test schema", "wks_for_": "a test workspace", "migration_": "a file's name", "in_force_": "an audit filter",
	"wks_": "a test workspace", "prj_": "a test project", "pw_": "a test role's password",
	"iapt-launch-": "a request's idempotency key", "propose-": "a request's idempotency key", "intelligence-": "a binary's name", "intelligence-run-": "a PDW key's name",
	"GIT_": "git's variables", "GIT_CONFIG_KEY_": "git's variables", "GIT_CONFIG_VALUE_": "git's variables",
	"http.":   "git's settings",
	"land-":   "a land receipt's name",
	"merge-":  "a pushed branch's commits, by its id",
	"k_live_": "Stripe's", "k_test_": "Stripe's",
	"upg_": "a test database", "pg_": "a Postgres catalog's name", "response.": "a gateway event's type", "incoming-": "a temporary directory",
	"tag_": "a run event's kind", "devbox-autoapprove-": "a notification's tag", "train-work-": "a merge train's directory",
	"packs-": "a temporary directory", "igt-": "a temporary directory", "show_": "an MCP tool's name", "s3.": "AWS's service name",
	"it-":  "a merge train's container",
	"bot_": "a proposal's operation", "bot_routine_": "a proposal's operation", "model_group_": "a proposal's operation",
}

func sample(prefix string) string {
	switch prefix {
	case "pdw_":
		return prefix + strings.Repeat("a", 12) + "_" + strings.Repeat("x", 30)
	case "v1.": // account, issued at in ms, expiry in s, signature
		return prefix + "7.1893456000000.1893542400." + strings.Repeat("aB3-_x9", 7)[:43]
	case "b1.", "m1.": // account, issued at in µs, expiry in s, session or MCP token, signature
		return prefix + "7.1893456000000000.1893542400.11111111-2222-4333-8444-555555555555." + strings.Repeat("aB3-_x9", 7)[:43]
	case "p1.": // account, session, issued at in µs, expiry in s, signature
		return prefix + "7.11111111-2222-4333-8444-555555555555.1893456000000000.1893542400." + strings.Repeat("aB3-_x9", 7)[:43]
	}
	return prefix + strings.Repeat("aB3-_x9", 7)[:43] // 32 bytes in unpadded base64
}

func TestEveryMintedSecretIsRefused(t *testing.T) {
	t.Parallel()
	for _, p := range slices.Sorted(maps.Keys(minted)) {
		s := sample(p)
		for _, text := range []string{s, "Authorization: Bearer " + s + "\n", "KEY=" + s, "read /run/x/" + s + ", then go on"} {
			if err := Validate(text); !errors.Is(err, ErrCredential) {
				t.Errorf("a %s (%s) is not refused in agent text", minted[p], p)
			} else if strings.Contains(err.Error(), s) {
				t.Errorf("the refusal of a %s repeats it", minted[p])
			}
		}
		// Naming the kind of secret, or a file that holds one, is no secret.
		for _, text := range []string{"The key starts with " + p + ".", p + "...", s[:len(p)+6] + "…", "Read KEY_FILE for the " + p + " key"} {
			if err := Validate(text); err != nil {
				t.Errorf("%q is refused", text)
			}
		}
	}
	if got, want := slices.Sorted(slices.Values(prefixes)), slices.Sorted(maps.Keys(minted)); !slices.Equal(got, want) {
		t.Errorf("prefixes = %v, want the minted ones %v", got, want)
	}
}

// TestEmbedTokensInLinksAreRefused: the token is refused in its link too, and what only resembles one is not.
func TestEmbedTokensInLinksAreRefused(t *testing.T) {
	t.Parallel()
	link := "https://intelligence.example.com/embed/workflow-proposals/11111111-2222-4333-8444-555555555555"
	if err := Validate("Review it: " + link + "?token=" + sample("v1.") + "&theme=dark"); !errors.Is(err, ErrCredential) {
		t.Error("a presigned link is not refused in agent text")
	}
	for _, text := range []string{link, link + "?token=" + "[REDACTED]", "v1.2.3 and v1.24.1893456000", sample("v1.")[:60], "GET /v1.0/users"} {
		if err := Validate(text); err != nil {
			t.Errorf("%q is refused", text)
		}
	}
}

var (
	underscored = regexp.MustCompile(`^(?:[a-z][a-z0-9_]*)?_(?:%[^%]*[a-z].*)?$`)
	versioned   = regexp.MustCompile(`^v[0-9]+\.(?:%.+)?$`)
	version     = regexp.MustCompile(`^[a-z][0-9]$`) // its dot is in the format
	joined      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(?:[_.-][A-Za-z0-9]+)*[_.-](?:%.+)?$`)
)

// TestNoMintedPrefixIsForgotten reads the code for the prefixes of secrets: a new one is in minted, which the
// tests above hold the pattern to, or in notSecrets, which says what it is.
func TestNoMintedPrefixIsForgotten(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for prefix, at := range mintedIn(t, "../../internal", "../../cmd") {
		seen[prefix] = true
		if minted[prefix] == "" && notSecrets[prefix] == "" {
			t.Errorf("%s: %q looks like a secret's prefix: list it in minted, and in the pattern, or in notSecrets", at, prefix)
		}
	}
	for p := range minted {
		if !seen[p] {
			t.Errorf("no code has the prefix %q any more", p)
		}
	}
}

// TestMintedInFindsEveryShape holds the reading itself to each way a prefix is written.
func TestMintedInFindsEveryShape(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ code, want string }{
		"with a digit":                {`var p = "inew2_"`, "inew2_"},
		"in a format":                 {`func f(s string) string { return fmt.Sprintf("inew_%s", s) }`, "inew_"},
		"a version in a format":       {`func f(s string) string { return fmt.Sprintf("v2.%d.%s", 1, s) }`, "v2."},
		"a dash, joined":              {`func f() string { return "inew-" + randomToken() }`, "inew-"},
		"a dash, from a constant":     {"const newPrefix = \"inew-\"\nfunc f() string { return newToken(newPrefix) }", "inew-"},
		"a dash, by its own encoding": {`func f(b []byte) string { return "inew-" + base64.RawURLEncoding.EncodeToString(b) }`, "inew-"},
		"a dot, in a format":          {`func f() string { return fmt.Sprintf("inew.%s", rand.Text()) }`, "inew."},
		"a version, by its own name":  {`func f(b []byte) string { kind := "n1"; return fmt.Sprintf("%s.%s", kind, base64.RawURLEncoding.EncodeToString(b)) }`, "n1."},
		"a digit and a dash, apart":   {"func f() string {\n s := randomToken()\n return \"new2-\" + s }", "new2-"},
		"a name, no secret":           {`func f(id string) string { return "run-" + id }`, ""},
	} {
		dir := t.TempDir()
		mints := "\nfunc randomToken() string { b := make([]byte, 32); rand.Read(b); return base64.RawURLEncoding.EncodeToString(b) }" +
			"\nfunc newToken(prefix string) string { b := make([]byte, 32); rand.Read(b); return prefix + hex.EncodeToString(b) }\n"
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"+tc.code+mints), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(slices.Sorted(maps.Keys(mintedIn(t, dir))), " "); got != tc.want {
			t.Errorf("%s: found %q, want %q", name, got, tc.want)
		}
	}
}

// mintedIn is what the code of roots, tests apart, may start a secret with, and where: every string that ends
// in an underscore, or in a version and a dot, before any verb of a format; and, in each function that makes
// a secret, every string or constant that ends in a dash or a dot too, and every string
// that is a version alone ("b1"). A function makes a secret when it writes bytes as base64 or hex text, or calls one that does so with random or signed bytes.
func mintedIn(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	type decl struct {
		node  ast.Node
		name  string
		calls map[string]bool
	}
	var decls []decl
	fset, consts, found := token.NewFileSet(), map[string][]string{}, map[string]string{}
	note := func(s string, at token.Pos, shapes ...*regexp.Regexp) {
		if slices.ContainsFunc(shapes, func(re *regexp.Regexp) bool { return re.MatchString(s) }) {
			s, _, _ = strings.Cut(s, "%")
			found[s] = fset.Position(at).String()
		}
	}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() && (e.Name() == "node_modules" || e.Name() == "testdata") {
				return filepath.SkipDir
			}
			if e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, d := range f.Decls {
				x := decl{node: d, calls: map[string]bool{}}
				if fn, ok := d.(*ast.FuncDecl); ok {
					x.name = fn.Name.Name
				}
				ast.Inspect(d, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.BasicLit:
						note(text(n), n.Pos(), underscored, versioned)
					case *ast.ValueSpec:
						for i, name := range n.Names {
							if i < len(n.Values) {
								if s := text(n.Values[i]); s != "" {
									consts[name.Name] = append(consts[name.Name], s)
								}
							}
						}
					case *ast.CallExpr:
						switch fn := n.Fun.(type) {
						case *ast.Ident:
							x.calls[fn.Name] = true
						case *ast.SelectorExpr:
							x.calls[fn.Sel.Name] = true
							if pkg, ok := fn.X.(*ast.Ident); ok {
								x.calls[pkg.Name+"."+fn.Sel.Name] = true
							}
						}
					}
					return true
				})
				decls = append(decls, x)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	encodes := func(d decl) bool { return d.calls["EncodeToString"] || d.calls["AppendEncode"] || d.calls["rand.Text"] }
	makers := map[string]bool{}
	for _, d := range decls {
		if d.name != "" && encodes(d) && (d.calls["rand.Read"] || d.calls["rand.Text"] || d.calls["hmac.New"]) {
			makers[d.name] = true
		}
	}
	for _, d := range decls {
		if !encodes(d) && !slices.ContainsFunc(slices.Collect(maps.Keys(d.calls)), func(c string) bool { return makers[c] }) {
			continue
		}
		ast.Inspect(d.node, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				note(text(n), n.Pos(), joined)
				if s := text(n); version.MatchString(s) {
					found[s+"."] = fset.Position(n.Pos()).String()
				}
			case *ast.Ident:
				for _, s := range consts[n.Name] {
					note(s, n.Pos(), joined)
				}
			}
			return true
		})
	}
	return found
}

// text is the string that e writes out, "" for anything else.
func text(e ast.Expr) string {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	s, _ := strconv.Unquote(lit.Value)
	return s
}
