package redact

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Made-up keys are put together here, so no scanner takes this file for one that holds a key.
var (
	pemBegin = "-----BEGIN " + "PRIVATE KEY-----"
	pemEnd   = "-----END " + "PRIVATE KEY-----"
	keyLine  = strings.Repeat("Ab1+", 16)
)

const caseID = "00000000-0000-4000-8000-000000000001"

// embedToken has the shape of an embed link's token, and a signature no key made.
var embedToken = "v1.7.1700000000000.1700086400." + strings.Repeat("Zz9_", 10) + "Zz9"
var panelToken = ".7.1700000000000000.1700086400." + caseID + "." + strings.Repeat("Zz9_", 10) + "Zz9"

// pairToken has the shape of a pairing code, and pairs with nothing.
var pairToken = strings.Repeat("QX7Z", 3)

func key(prefix, chars string, n int) string { return prefix + strings.Repeat(chars, n) }

// ruleCases are made-up texts: hide is what must be gone from each ("" when nothing in it is a secret),
// and rule the precise rule that finds it.
var ruleCases = []struct{ name, in, hide, rule string }{
	{"database URL", "DATABASE_URL=postgres://app:" + "madeup-Pass1" + "@db.example.com:5432/app", "madeup-Pass1", "database_url"},
	{"cut off after the host starts", "postgres://app:" + "madeup-Pass1" + "@d", "madeup-Pass1", "database_url"},
	{"cut off at the @", "postgres://app:" + "madeup-Pass1" + "@", "madeup-Pass1", "database_url"},
	{"cut off in the password", "url: postgresql://app:" + "madeup-Pa", "madeup-Pa", "database_url_cut"},
	{"cut off with an ellipsis", "mysql://app:" + "madeup-Pa" + "\n... [90 lines cut]", "madeup-Pa", "database_url_cut"},
	{"no user", "redis://:" + "madeup-Pass1" + "@cache.example.com:6379/0", "madeup-Pass1", "database_url"},
	{"driver in the scheme", "postgresql+asyncpg://app:" + "madeup-Pass1" + "@db.example.com/app", "madeup-Pass1", "database_url"},
	{"question mark and hash in a database password", "postgres://app:" + "made?up#Pass1" + "@db.example.com/app", "made?up#Pass1", "database_url"},
	{"JSON-escaped ampersand", `{\"url\":\"postgres://app:` + `made\u0026up1` + `@db.example.com/app\"}`, `made\u0026up1`, "database_url"},
	{"starts with a dollar", "postgres://app:" + "$Made7up" + "@db.example.com/app", "$Made7up", "database_url"},
	{"web URL", "https://alice:" + "madeup-Pass1" + "@example.com/repo.git", "madeup-Pass1", "url_password"},
	{"web URL in escaped JSON", `{\"remote\":\"https://alice:` + "madeup-Pass1" + `@example.com/repo.git\"}`, "madeup-Pass1", "url_password"},

	{"web URL, one character before an @", "https://alice:" + "p@madeup-Pass1" + "@example.com/repo.git", "madeup", "url_password"},
	{"web URL, @ first", "https://u:" + "@madeup-Pass1" + "@example.com/", "madeup", "url_password"},
	{"database URL, @ first", "postgres://u:" + "@madeup-Pass1" + "@db.example.com/x", "madeup", "database_url"},
	{"database URL with escaped slashes, @ first", `postgres:\/\/u:` + "@madeup-Pass1" + `@db.example.com\/x`, "madeup", "database_url"},
	{"embed link joined to a URL", "https://app.example.com/embed/signoffs/" + caseID + "?token=" + embedToken + "+https://alice:" + "madeup-Pass1" + "@example.com/r", "madeup", "url_password"},
	{"web URL, @ later", "https://alice:" + "first@madeup-Pass1@x" + "@example.com/repo.git", "madeup", "url_password"},
	{"web URL, @ and a comma", "https://alice:" + "p@mad,eup-Pass1" + "@example.com/repo.git", "eup-Pass1", "url_password"},
	{"web URL with escaped slashes", `{\"url\":\"https:\/\/alice:` + "madeup-Pass1" + `@example.com\/repo.git\"}`, "madeup", "url_password"},
	{"web URL with doubly escaped slashes", `https:\\/\\/alice:` + "madeup-Pass1" + `@example.com\\/repo.git`, "madeup", "url_password"},
	{"digits only", "https://alice:" + "73519" + "@example.com/repo.git", "73519", "url_password"},
	{"starts with digits", "https://alice:" + "73madeup" + "@example.com/repo.git", "madeup", "url_password"},
	{"database URL, one character before an @", "postgres://app:" + "p@madeup-Pass1" + "@db.example.com/app", "madeup", "database_url"},
	{"database URL, @ later", "postgres://app:" + "first@madeup-Pass1" + "@db.example.com/app", "madeup", "database_url"},
	{"database URL with escaped slashes", `{\"url\":\"postgres:\/\/app:` + "madeup-Pass1" + `@db.example.com\/app\"}`, "madeup", "database_url"},
	{"database URL with escaped slashes, cut off", `postgres:\/\/app:` + "madeup-Pa", "madeup", "database_url_cut"},
	{"slash in a database password", "postgres://app:" + "ab/madeup-Pass1" + "@db.example.com/app", "madeup", "database_url"},
	{"slash and @ in a database password", "postgres://app:" + "ab/x@madeup-Pass1" + "@db.example.com/app", "madeup", "database_url"},

	{"private key", "x " + pemBegin + "\n" + keyLine + "\n" + keyLine + "\nAb1+Ab==\n" + pemEnd + " y", "Ab1+", "private_key"},
	{"private key with escaped newlines", `"private_key": "` + pemBegin + `\n` + keyLine + `\n` + keyLine + `\nAb1+\n` + pemEnd + `\n"`, "Ab1+", "private_key"},
	{"private key with doubly escaped newlines", pemBegin + `\\n` + keyLine + `\\nAb1+\\n` + pemEnd, "Ab1+", "private_key"},
	{"private key with line numbers", "1\t" + pemBegin + "\n     2\t" + keyLine + "\n     3→" + keyLine + "\n     4\tAb1+\n     5\t" + pemEnd, "Ab1+", "private_key"},
	{"private key in a diff", "+" + pemBegin + "\n+" + keyLine + "\n+" + keyLine + "\n+" + pemEnd, "Ab1+Ab1+", "private_key"},
	{"old key with headers", "-----BEGIN " + "RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00FF\n\n" + keyLine + "\n-----END " + "RSA PRIVATE KEY-----", "Ab1+", "private_key"},
	{"private key cut off", pemBegin + "\n" + keyLine + "\n" + keyLine + "\nAb1+Ab", "Ab1+", "private_key"},
	{"end of a private key", keyLine + "\n" + keyLine + "\nAb1+\n" + pemEnd, "Ab1+", "private_key"},

	{"own key", "key " + key("ibk_", "Ab1", 15), "Ab1Ab1", "intelligence_or_pdw_key"},
	{"agent token", "Bearer " + key("iapt_", "Ab1", 15), "Ab1Ab1", "intelligence_or_pdw_key"},
	{"host PDW key", key("ihp"+"_", "Ab1", 15), "Ab1Ab1", "intelligence_or_pdw_key"},
	{"chat app token", key("xapp"+"-1-", "Ab1", 8), "Ab1Ab1", "github_or_slack_token"},
	{"password hash", "$argon2id" + "$v=19$m=65536,t=3,p=4$" + strings.Repeat("Ab1", 6) + "$" + strings.Repeat("Ab1", 12), "Ab1Ab1", "password_hash"},
	{"provider key", "k=" + key("sk-"+"ant-", "Ab1", 9), "Ab1Ab1", "provider_or_cloud_key"},
	{"plain provider key", "k=" + key("sk"+"-", "Ab1", 9), "Ab1Ab1", "provider_or_cloud_key"},
	{"cloud key id", "id " + key("AK"+"IA", "AB12", 4), "AB12AB12", "provider_or_cloud_key"},
	{"code host token", "https://" + key("ghp"+"_", "Ab1", 12) + "@example.com", "Ab1Ab1", "github_or_slack_token"},
	{"chat webhook", "https://hooks.slack" + ".com/services/T0ABCDEFG/B0ABCDEFG/" + strings.Repeat("Ab1", 8), "Ab1Ab1", "github_or_slack_token"},
	{"payment key", key("sk"+"_live_", "Ab1", 8), "Ab1Ab1", "service_key"},
	{"network key", key("tskey"+"-auth-", "Ab1", 8), "Ab1Ab1", "service_key"},
	{"registry token", key("npm"+"_", "Ab1", 12), "Ab1Ab1", "service_key"},
	{"key after an escaped line end", `{\"a\":\"x\n` + key("sk-"+"or-v1-", "ab12", 16), "ab12ab12", "provider_or_cloud_key"},
	{"key in color", "\x1b[32m" + key("ghp"+"_", "Ab1", 12) + "\x1b[0m", "Ab1Ab1", "github_or_slack_token"},
	{"database URL after an escaped line end", `x\npostgres://app:` + "made?up#Pass1" + "@db.example.com/app", "made?up#Pass1", "database_url"},

	{"embed link", `{"embedURL":"https://app.example.com/embed/workflow-proposals/` + caseID + `?token=` + embedToken + `"}`, "Zz9_Zz9_", "embed_token"},
	{"embed link in escaped JSON", `{\"embed_url\":\"https://app.example.com/embed/signoffs/` + caseID + `?ask=7\u0026token=` + embedToken + `\"}`, "Zz9_Zz9_", "embed_token"},
	{"embed link with escaped slashes", `https:\/\/app.example.com\/embed\/signoffs\/` + caseID + `?ask=7&token=` + embedToken, "Zz9_Zz9_", "embed_token"},
	{"embed link, URL-encoded", `https://app.example.com/embed/signoffs/` + caseID + `%3Fask%3D7%26token%3D` + embedToken, "Zz9_Zz9_", "embed_token"},
	{"embed link cut off", `curl 'https://app.example.com/embed/schedules/` + caseID + `?token=v1.7.17000000`, "v1.7.17", "embed_token"},
	{"embed token alone", "T=" + embedToken + "; echo", "Zz9_Zz9_", "embed_token"},
	{"Bots panel token alone", "T=b1" + panelToken + "; echo", "Zz9_Zz9_", "embed_token"},
	{"MCP panel token alone", "T=m1" + panelToken + "; echo", "Zz9_Zz9_", "embed_token"},

	{"pairing link, fragment", "open https://box.example.com:3773/pair#token=" + pairToken + " now", pairToken, "pairing_token"},
	{"pairing link, query", "https://box.example.com/pair?token=" + pairToken, pairToken, "pairing_token"},
	{"pairing link, short token", "https://box.example.com/pair#token=" + "Zq7", "Zq7", "pairing_token"},
	{"pairing link, slash after the path", "https://box.example.com/pair/?token=" + pairToken, pairToken, "pairing_token"},
	{"pairing link, parameters around a fragment token", "https://box.example.com/pair#foo=1&token=" + pairToken + "&bar=2", pairToken, "pairing_token"},
	{"pairing link, query before the fragment", "https://app.example.com/pair?host=https%3A%2F%2Fbox.example.com%3A3773%2F#token=" + pairToken, pairToken, "pairing_token"},
	{"pairing link, its path alone", "GET /pair?a=1&token=" + pairToken + " 200", pairToken, "pairing_token"},
	{"pairing link in escaped JSON", `{\"url\":\"https:\/\/box.example.com\/pair?a=1\u0026token=` + pairToken + `\"}`, pairToken, "pairing_token"},
	{"pairing link in HTML", `<a href='https://box.example.com/pair?a=1&amp;token=` + pairToken + `'>`, pairToken, "pairing_token"},
	{"pairing link in Markdown", "**[Pair](https://box.example.com/pair#token=" + pairToken + ")**", pairToken, "pairing_token"},
	{"app pairing link", "t3code://pair?token=" + pairToken, pairToken, "pairing_token"},
	{"app pairing link, parameters around", "t3code://pair?host=box.example.com&token=" + pairToken + "&label=desk", pairToken, "pairing_token"},
	{"app pairing link, fragment", "t3code://pair#token=" + pairToken + "&label=desk", pairToken, "pairing_token"},
	{"app pairing link around a web one", "t3code://pair?pairingUrl=https%3A%2F%2Fbox.example.com%2Fpair%23token%3D" + pairToken + "&label=desk", pairToken, "pairing_token"},
	{"app pairing link of another channel", "t3code-dev://pair?pairingUrl=https%3a%2f%2fbox.example.com%2fpair%3ftoken%3d" + pairToken, pairToken, "pairing_token"},
	{"pairing link encoded twice", "https://example.com/go?to=t3code%3A%2F%2Fpair%3FpairingUrl%3Dhttps%253A%252F%252Fbox.example.com%252Fpair%2523token%253D" + pairToken, pairToken, "pairing_token"},

	{"signed token", key("ey"+"J", "Ab1", 5) + "." + key("ey"+"J", "Ab1", 5) + "." + strings.Repeat("Ab1", 5), "Ab1Ab1", "jwt"},

	{"empty password", "postgres://app:@" + "db.example.com/app mysql://root:@localhost:3306/app redis://:@cache https://alice:@" + "example.com,bob@example.com", "", ""},
	{"port, then an address", "http://localhost:3000,alice@example.com http://localhost:3000;alice@example.com http://localhost:3000|alice@example.com", "", ""},
	{"port in a markdown link", "[app](http://localhost:3000),[mail](mailto:alice@example.com)", "", ""},
	{"database port, then an address", "postgres://localhost:5432,alice@example.com postgres://localhost:5432/app?to=alice@example.com", "", ""},
	{"URL put together in code", "'postgres://app:'+password+'@'+host 'https://alice:%(pw)s@example.com' https://%s:%s@%s", "", ""},
	{"long names in code", "re_export_everythingfromthemodule", "", ""},
	{"URLs with @ in the path", `https://example.com:8080/@scope/name https:\/\/example.com:8080\/@scope`, "", ""},
	{"port, then an address in a list", `["http://localhost:8080","alice@example.com"]`, "", ""},
	{"port and query", "http://localhost:8080?to=alice@example.com", "", ""},
	{"database port at the end", "postgres://localhost:5432", "", ""},
	{"no password", "postgres://app@" + "db.example.com/app ssh://git@example.com:22/x", "", ""},
	{"shell variable", "postgres://app:$DB_PASSWORD@" + "db.example.com/app https://x:${TOKEN}@example.com", "", ""},
	{"template and placeholder", "f'postgres://{user}:{password}@{host}' postgres://user:<password>@host postgres://app:****@db", "", ""},
	{"already hidden", "postgres://app:" + Marker + "@db.example.com/app", "", ""},
	{"code about private keys", `if strings.Contains(s, "` + pemBegin + `") { return errors.New("no") } // ` + pemEnd, "", ""},
	{"public key", "-----BEGIN PUBLIC KEY-----\n" + keyLine + "\n-----END PUBLIC KEY-----", "", ""},
	{"code with tokens", `token = parseToken(input); apiKey := os.Getenv("API_KEY"); password: string; --token "$TOKEN"`, "", ""},
	{"embed link without its token", "/embed/workflow-proposals/" + caseID + "?token=${token} /embed/schedules/{id}?token=<token> embed.html?token=x", "", ""},
	{"name that starts like a key", "sk-" + "loading-spinner-overlay-container task-1234567890-1234567890-1234", "", ""},
	{"SSH key types", "sk-" + "ssh-ed25519-cert-v01@" + "openssh.com,sk-" + "ecdsa-sha2-nistp256@" + "openssh.com", "", ""},
	{"pairing link without its token", "https://box.example.com/pair https://box.example.com/pair?host=box.example.com#label=desk t3code://pair?label=desk /pair#token= ", "", ""},
	{"pairing link with a placeholder", "https://box.example.com/pair#token=<token> t3code://pair?token=${TOKEN} /pair?token={token} /pair?token=$TOKEN /pair#token=... /pair#token=" + Marker, "", ""},
	{"token of another page", "https://example.com/page?token=abcdef https://example.com/pairs?token=abcdef https://example.com/repair#token=abcdef https://example.com/pair/new?token=abcdef", "", ""},
	{"other parameter of a pairing link", "https://box.example.com/pair?mytoken=abcdef&tokens=abcdef&a=token", "", ""},
	{"approval link", "https://app.example.com/workflow-proposals/" + caseID + " https://app.example.com/agent-tokens#token-" + caseID, "", ""},
	{"hash and id", "sha256:" + strings.Repeat("0a1b", 16) + " 00000000-0000-4000-8000-000000000001", "", ""},
}

func TestStoredHidesSecretsAndKeepsCode(t *testing.T) {
	t.Parallel()
	for _, tc := range ruleCases {
		t.Run(tc.name, func(t *testing.T) {
			got, hit := Stored(tc.in)
			if tc.rule == "" {
				if got != tc.in || hit != nil {
					t.Fatalf("Stored changed ordinary text to %q (%v)", got, hit)
				}
				return
			}
			if strings.Contains(got, tc.hide) || !strings.Contains(got, Marker) {
				t.Errorf("Stored = %q, still holds %q", got, tc.hide)
			}
			if !slices.Contains(hit, tc.rule) {
				t.Errorf("rules = %v, want %s", hit, tc.rule)
			}
			if again, hit := Stored(got); again != got || hit != nil {
				t.Errorf("a second pass changed %q to %q (%v)", got, again, hit)
			}
			if all := All(tc.in); strings.Contains(all, tc.hide) {
				t.Errorf("All = %q, still holds %q", all, tc.hide)
			}
		})
	}
}

// One pass hides every secret of a text, however many are joined in one word, and leaves none for a second.
func TestStoredHidesJoinedSecretsInOnePass(t *testing.T) {
	t.Parallel()
	for _, tc := range ruleCases {
		if tc.rule == "" || strings.Contains(tc.name, "cut off") {
			continue // what is cut off ends its text
		}
		for _, sep := range []string{",", ";", "|", "','", ")[b](", " ", `\n`, "&x=1&"} {
			for n := 2; n <= 3; n++ {
				text := strings.TrimSuffix(strings.Repeat(tc.in+sep, n), sep)
				got, _ := Stored(text)
				if strings.Contains(got, tc.hide) {
					t.Errorf("%s, %d joined by %q: %q", tc.name, n, sep, got)
				}
				if again, hit := Stored(got); again != got || hit != nil {
					t.Errorf("%s, %d joined by %q: a second pass changed %q to %q (%v)", tc.name, n, sep, got, again, hit)
				}
			}
		}
	}
	link := "https://app.example.com/embed/signoffs/" + caseID + "?token="
	for _, text := range []string{
		link + embedToken + "&token=" + embedToken + "&ask=7&token=" + embedToken,
		link + embedToken + "&token=" + embedToken[:20],
		link + "madeupvalue1&token=madeupvalue2&token=madeupvalue3",
		link + embedToken + link + embedToken,
	} {
		got, _ := Stored(text)
		if strings.Contains(got, "Zz9_") || strings.Contains(got, "v1.7") || strings.Contains(got, "madeup") {
			t.Errorf("%q left %q", text, got)
		}
		if again, hit := Stored(got); again != got || hit != nil {
			t.Errorf("a second pass changed %q to %q (%v)", got, again, hit)
		}
	}
}

// A password is hidden and what comes after its host stays.
func TestStoredKeepsWhatFollowsAURL(t *testing.T) {
	t.Parallel()
	pw := "madeup-Pass1"
	for _, after := range []string{
		"db.example.com,alice@example.com", "db.example.com;alice@example.com", "db.example.com:5432|alice@example.com", "db.example.com)[mail](mailto:alice@example.com)",
		"db.example.com&to=alice@example.com", "db.example.com/app,alice@example.com", "db.example.com/app?to=alice@example.com", "db.example.com', 'alice@example.com'",
		"db.example.com,https://example.com/@scope", "db,https://bob@example.com/x", "db1.example.com,db2.example.com/app",
	} {
		for _, scheme := range []string{"postgres", "https"} {
			got, _ := Stored(scheme + "://app:" + pw + "@" + after)
			if want := scheme + "://app:" + Marker + "@" + after; got != want {
				t.Errorf("%q, want %q", got, want)
			}
		}
	}
	for _, sep := range []string{",", ";", "|", "&next="} {
		for _, host := range []string{"db", "db.example.com", "db.example.com/app"} {
			one := func(p string) string { return "postgres://app:" + p + "@" + host }
			got, _ := Stored(one(pw) + sep + one(pw))
			if want := one(Marker) + sep + one(Marker); got != want {
				t.Errorf("%q, want %q", got, want)
			}
		}
	}
}

// Every prefix this program puts before a key of its own is known here.
func TestOwnKeyPrefixesAreHidden(t *testing.T) {
	t.Parallel()
	literal := regexp.MustCompile("\"(i[a-z]{2,5}_)\"")
	found := map[string]bool{}
	err := filepath.WalkDir("..", func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		for _, m := range literal.FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) < 10 || !found["ihp_"] {
		t.Fatalf("found only %v", found)
	}
	for prefix := range found {
		if got, _ := Stored(key(prefix, "Ab1", 15)); got != Marker {
			t.Errorf("a key starting %s is stored as it is", prefix)
		}
	}
}

func TestStoredKeepsWhatIsAroundASecret(t *testing.T) {
	t.Parallel()
	got, _ := Stored("before postgres://app:" + "madeup-Pass1" + "@db.example.com:5432/app after")
	if want := "before postgres://app:" + Marker + "@db.example.com:5432/app after"; got != want {
		t.Errorf("url: %q, want %q", got, want)
	}
	got, _ = Stored("before\n" + pemBegin + "\n" + keyLine + "\n" + pemEnd + "\nafter this")
	if want := "before\n" + Marker + "\nafter this"; got != want {
		t.Errorf("key: %q, want %q", got, want)
	}
}

// Only the value of a pairing link's token goes: its host, its other parameters and the text around it stay.
func TestPairingHidesOnlyTheToken(t *testing.T) {
	t.Parallel()
	tok := pairToken
	for _, in := range []string{
		"Open https://box.example.com:3773/pair#token=%s.",
		"Open https://box.example.com:3773/pair?token=%s, then go on",
		"(https://box.example.com/pair#foo=1&token=%s&bar=2)",
		"https://box.example.com/pair?token=%s&host=a.example.com#label=desk",
		"https://box.example.com/pair?token=%s#token=%s&bar=2",
		"https://box.example.com/pair?token=%s&token=%s",
		"https://box.example.com/pair?host=http://[::1]:3773&token=%s",
		"t3code://pair?token=%s&label=desk&next=https://example.com/docs",
		"t3code://pair?label=desk#a=1&token=%s&b=2",
		"t3code://pair?pairingUrl=https%%3A%%2F%%2Fbox.example.com%%2Fpair%%23a%%3D1%%26token%%3D%s%%26b%%3D2&label=desk",
		"t3code://pair?pairingUrl=https%%3A%%2F%%2Fbox.example.com%%2Fpair%%23token%%3D%s&token=%s&label=desk",
		"[Pair](https://box.example.com/pair#token=%s) or [the app](t3code://pair?token=%s), see https://example.com/docs?token=kept",
		"https://box.example.com/pair#token=%s\nhttps://example.com/docs?token=kept",
	} {
		args := func(v string) []any { return slices.Repeat([]any{v}, strings.Count(in, "%s")) }
		text, want := fmt.Sprintf(in, args(tok)...), fmt.Sprintf(in, args(Marker)...)
		if got := Pairing(text); got != want {
			t.Errorf("Pairing = %q\nwant      %q", got, want)
		}
		if got, hit := Stored(text); got != want || !slices.Equal(hit, []string{"pairing_token"}) {
			t.Errorf("Stored = %q (%v)\nwant     %q", got, hit, want)
		}
		if got := Pairing(want); got != want {
			t.Errorf("a second pass changed %q to %q", want, got)
		}
	}
	// a link ends where its text does, and the token of another link in one of its parameters is not its own
	for _, in := range []string{
		"[Pair](https://box.example.com:3773/pair#token=%s),[Docs](https://example.com/docs?token=kept)",
		"[Pair](https://box.example.com:3773/pair#token=%s)[Docs](https://example.com/docs?token=kept)",
		"[Pair](https://box.example.com/pair?token=%s&b=2)[Docs](https://example.com/docs?a=1&token=kept)",
		`https://box.example.com/pair#token=%s\nhttps://example.com/docs?token=kept`,
		`https://box.example.com/pair?token=%s&b=2\r\nhttps://example.com/docs?a=1&token=kept`,
		`https://box.example.com/pair?token=%s&b=2\thttps://example.com/docs?a=1&token=kept`,
		"https://box.example.com/pair?a=1,https://example.com/docs?token=kept",
		"https://box.example.com/pair?a=1,https://example.com/docs?b=2&token=kept",
		"https://box.example.com/pair?a=1;https://example.com/docs?b=2&token=kept#token=kept",
		"https://box.example.com/pair?a=1|https://example.com/docs#b=2&token=kept",
		"https://box.example.com/pair,https://example.com/docs?token=kept",
		"['https://box.example.com/pair?token=%s&a=1','https://example.com/docs?b=2&token=kept']",
		"t3code://pair?a=1&token=%s&next=https%%3A%%2F%%2Fe.example.com%%2Fx%%3Ftoken%%3Dkept",
		"t3code://pair?next=https%%3A%%2F%%2Fe.example.com%%2Fx%%3Fa%%3D1%%26token%%3Dkept&token=%s",
		"https://box.example.com/pair?next=https://e.example.com/x?token=kept",
		"https://box.example.com/pair?next=https://e.example.com/x?token=kept&token=%s&b=2",
		"t3code://pair?pairingUrl=https%%3A%%2F%%2Fbox.example.com%%2Fpair%%3Ftoken%%3D%s%%26next%%3Dhttps%%253A%%252F%%252Fe.example.com%%252Fx%%253Ftoken%%253Dkept",
		"t3code://pair?pairingUrl=https%%3A%%2F%%2Fbox.example.com%%2F%%23token%%3D%s&label=desk",
		"https://box.example.com/pair?scopes=a,b:c&token=%s",
		"https://box.example.com/pair?a=x,y&host=http://[::1]:3773&label=desk(old)&token=%s&b=2",
		`https:\/\/box.example.com\/pair?next=https:\/\/e.example.com\/x\u0026token=%s\u0026b=2`,
		"https://box.example.com/pair?a=1&amp;b=2&amp;token=%s&amp;c=3",
		"https://box.example.com/pair?a=(https://b.example.com/pair?b=1)&token=%s&c=3",
		"https://box.example.com/pair?next=https%%3A%%2F%%2Fb.example.com%%2Fpair%%3Fb%%3D1&token=%s",
		"https://box.example.com/pair?token=%s/pair?token=%s",
	} {
		args := func(v string) []any { return slices.Repeat([]any{v}, strings.Count(in, "%s")) }
		text, want := fmt.Sprintf(in, args(tok)...), fmt.Sprintf(in, args(Marker)...)
		for _, x := range []string{text, want} {
			if got := Pairing(x); got != want {
				t.Errorf("Pairing = %q\nwant      %q", got, want)
			}
		}
	}
	// percent-encoded characters of a token go with it
	if got := Pairing("/pair#token=ab%26cd%2Fef&x=1"); got != "/pair#token="+Marker+"&x=1" {
		t.Errorf("encoded token: %q", got)
	}
	// and it leaves every other secret to the other rules
	for _, tc := range ruleCases {
		if got := Pairing(tc.in); tc.rule != "pairing_token" && got != tc.in {
			t.Errorf("%s: Pairing changed it to %q", tc.name, got)
		}
	}
}

// pairRuns are made-up texts with no break in them, each a run of parts of links: a link that is read to the end of the
// text for each part takes time by the square of its length.
var pairRuns = map[string]struct{ head, part string }{
	"web links":                    {"", "/pair?token=x&"},
	"fragments":                    {"", "/pair#token=x&"},
	"query, then fragment":         {"", "/pair?a=1#token=x&"},
	"app links with no token":      {"", "t3code://pair?a=1&"},
	"app links":                    {"", "t3code://pair?a=1&token=x&"},
	"parameters":                   {"/pair?", "a=1&"},
	"tokens":                       {"/pair?", "token=x&"},
	"lists":                        {"/pair?", "a=1,b;c|"},
	"links in a list":              {"", "/pair?a=1,b&token=x,"},
	"brackets":                     {"/pair?a=", "(b)[::1]'c"},
	"open brackets":                {"", "/pair?a=(b"},
	"wrapped links":                {"", "/pair?pairingUrl=a%3Ftoken%3Dx&"},
	"wrapped links with no token":  {"", "/pair?pairingUrl=a%3Fb%3D1&"},
	"encoded links":                {"", "%2Fpair%3Ftoken%3Dx%26"},
	"encoded links with no token":  {"", "%2Fpair%3Fa%3D1%26"},
	"encoded twice":                {"", "%252Fpair%253Ftoken%253Dx%2526"},
	"encoded links in links":       {"", "/pair?a=1/pair%3Ftoken%3Dx"},
	"links encoded twice in links": {"", "/pair?a=1/pair%253Ftoken%253Dx"},
	"twice in once":                {"", "/pair%3Fa/pair%253Ftoken%253Dx"},
	"token values":                 {"/pair?token=", "x."},
	"paths":                        {"", "/pair"},
	"escaped slashes":              {"/pair", "\\/pair?a\\"},
	"backslashes":                  {"/pair?a=1", "\\"},
	"ampersands":                   {"/pair?a=1", "&"},
}

// Tool output is not to be trusted, and long: time to hide in it goes up only as its length does.
func TestPairingTakesTimeByLength(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 256 KB timing stress test in -short mode")
	}
	const size, most = 256 << 10, 15 * time.Second // about one second when it does
	for name, run := range pairRuns {
		t.Run(name, func(t *testing.T) {
			text := run.head + strings.Repeat(run.part, size/len(run.part))
			raw, err := json.Marshal(map[string]string{"text": text})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan time.Duration, 1)
			go func() {
				start := time.Now()
				Pairing(text)
				if _, _, err := JSON(raw); err != nil {
					t.Error(err)
				}
				done <- time.Since(start)
			}()
			select {
			case took := <-done:
				t.Logf("%d KB twice in %s", size>>10, took)
			case <-time.After(most):
				t.Fatalf("not done with %d KB in %s", size>>10, most)
			}
		})
	}
}

func TestJSONKeepsShape(t *testing.T) {
	t.Parallel()
	url := "postgres://app:" + "madeup-Pass1" + "@db.example.com/app"
	hidden := "postgres://app:" + Marker + "@db.example.com/app"
	in := `{"type":"tool_call","n":12345678901234567890,"f":1.50,"ok":true,"none":null,"detail":{"output":"a\nurl ` + url + ` <b>","list":["` + url + `",3]},` +
		`"` + url + `":1,"` + strings.Replace(url, "madeup", "second", 1) + `":2}`
	want := `{"type":"tool_call","n":12345678901234567890,"f":1.50,"ok":true,"none":null,"detail":{"output":"a\nurl ` + hidden + ` <b>","list":["` + hidden + `",3]},` +
		`"` + hidden + `":1,"` + hidden + ` 2":2}`
	got, hit, err := JSON(json.RawMessage(in))
	if err != nil || !reflect.DeepEqual(hit, []string{"database_url"}) {
		t.Fatalf("hit %v, err %v", hit, err)
	}
	decode := func(s string) (v any) {
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if !reflect.DeepEqual(decode(string(got)), decode(want)) {
		t.Errorf("JSON = %s\nwant   %s", got, want)
	}
	// JSON's own escapes do not hide a secret from the check that skips decoding
	for _, esc := range []string{strings.ReplaceAll(url, "/", `\/`), strings.ReplaceAll(url, ":", `\u003a`)} {
		if got, _, err := JSON(json.RawMessage(`{"text":"` + esc + `"}`)); err != nil || strings.Contains(string(got), "madeup") {
			t.Errorf("escaped: %s %v", got, err)
		}
	}
	plain := json.RawMessage(`{ "text": "nothing here",  "n": 1 }`)
	if got, hit, err := JSON(plain); err != nil || hit != nil || string(got) != string(plain) {
		t.Errorf("plain item changed: %s %v %v", got, hit, err)
	}
}

// Stored text is counted by rule with SQL, so each precise rule finds the same cases in Postgres.
func TestRulesMatchTheSameInPostgres(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Fatal("TEST_DATABASE_URL is not set: run make test-pkg PKG=./internal/redact")
	}
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	for name, run := range pairRuns { // counting is quick too
		text := run.head + strings.Repeat(run.part, (64<<10)/len(run.part))
		for i := range Rules {
			if Rules[i].Name != pairingRule {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var got bool
			err := conn.QueryRow(ctx, "SELECT $1::text ~ $2::text", text, Rules[i].Postgres()).Scan(&got)
			cancel()
			if err != nil {
				t.Fatalf("a run of %s: %v", name, err)
			}
			if want := Rules[i].re.MatchString(text); got != want {
				t.Errorf("a run of %s: Postgres %v, Go %v", name, got, want)
			}
		}
	}
	for i := range Rules {
		r := &Rules[i]
		if !r.Precise {
			continue
		}
		for _, tc := range ruleCases {
			var got bool
			if err := conn.QueryRow(context.Background(), "SELECT $1::text ~ $2::text", tc.in, r.Postgres()).Scan(&got); err != nil {
				t.Fatalf("%s: %v", r.Name, err)
			}
			if want := r.re.MatchString(tc.in); got != want {
				t.Errorf("%s on %q: Postgres %v, Go %v", r.Name, tc.name, got, want)
			}
		}
	}
}

// Reading only the words around a rule's literals finds what reading the whole text does.
func TestWindowsFindWhatTheWholeTextHolds(t *testing.T) {
	t.Parallel()
	var texts []string
	for i, a := range ruleCases {
		b := ruleCases[(i*7+3)%len(ruleCases)]
		for _, sep := range []string{`\n`, `"`, ""} {
			texts = append(texts, a.in+sep+b.in)
		}
		texts = append(texts, a.in, strings.Repeat("é ", 20)+a.in+" "+b.in+strings.Repeat("— ", 20)+a.in)
	}
	pad := strings.Repeat("é ", keyReach/2) // longer than what is read around a private key's lines
	texts = append(texts, pad+pemBegin+"\n"+keyLine+"\n"+pemEnd+pad+keyLine+"\n"+pemEnd)
	for i := range Rules {
		r := &Rules[i]
		if r.any == nil {
			continue // reads the whole text anyway
		}
		for _, text := range texts {
			if len(text) > keyReach && !r.wide {
				continue
			}
			got, hit := r.hide(text)
			want := text
			for r.re.MatchString(want) {
				want = r.replace(want)
			}
			if got != want || hit != r.re.MatchString(text) {
				t.Fatalf("%s on %.200q: by words and whole differ", r.Name, text)
			}
		}
	}
}

func BenchmarkJSON(b *testing.B) {
	line := `level=info msg=\"served /api/items\" url=https://example.com:8080/api/items?page=2 took=12ms re_use=1 dp.x\n`
	big := json.RawMessage(`{"type":"tool_call","detail":{"output":"` + strings.Repeat(line, 1<<20/len(line)) + `"}}`)
	for _, c := range []struct {
		name string
		item json.RawMessage
	}{{"2KB", json.RawMessage(`{"type":"tool_call","detail":{"output":"` + strings.Repeat(line, 20) + `"}}`)}, {"1MB", big},
		{"1MB no literal", json.RawMessage(`{"type":"assistant_message","text":"` + strings.Repeat("plain words here ", 1<<16) + `"}`)}} {
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(c.item)))
			for b.Loop() {
				if _, _, err := JSON(c.item); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
