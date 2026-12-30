package botguard

import (
	"regexp"
	"strings"
)

var (
	psqlFlags  = flags{values: "cdfvLoFPRThpU"}
	remoteURL  = regexp.MustCompile(`(?i)^postgres(ql)?://`)
	localURL   = regexp.MustCompile(`(?i)^postgres(ql)?://([^@/]*@)?(localhost|127\.0\.0\.1|\[::1\]|/|:)`)
	production = regexp.MustCompile(`(?i)(^|[^a-z])prod(uction)?([^a-z]|$)`)
)

// psql refuses a write to a production database: one over ssh, in a container, at another host, or named so. One that a test
// has for itself is free, and so is one on this computer that nothing tells more of.
func (w *walker) psql(args []string, in *string, at place, set map[string]string) {
	var sql []string
	var target []string
	named, host := false, ""
	for k, v := range set {
		if strings.HasPrefix(k, "PG") {
			target = append(target, v)
			if k == "PGHOST" {
				host = v
			}
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		var flag, value string
		switch {
		case a == "--help" || a == "--version" || a == "-l" || a == "--list" || a == "-?":
			return
		case strings.HasPrefix(a, "--"):
			name, v, has := strings.Cut(a, "=")
			flag, value = name, v
			if !has && strings.Contains(" --command --dbname --file --host --username --port --variable --set --pset --output ", " "+name+" ") && i+1 < len(args) {
				i++
				value = args[i]
			}
		case len(a) > 1 && a[0] == '-':
			at := strings.IndexAny(a[1:], psqlFlags.values)
			if at < 0 {
				continue
			}
			flag, value = "-"+a[at+1:at+2], a[at+2:]
			if value == "" && i+1 < len(args) {
				i++
				value = args[i]
			}
		default:
			target = append(target, a)
			continue
		}
		switch flag {
		case "-c", "--command":
			sql, named = append(sql, value), true
		case "-f", "--file":
			named = true
			if value == "-" && in != nil {
				sql = append(sql, *in)
			} else {
				sql = append(sql, w.files[value])
			}
		case "-d", "--dbname":
			target = append(target, value)
		case "-h", "--host":
			host = value
		}
	}
	if !named && in != nil {
		sql = append(sql, *in)
	}
	target = append(target, host, at.target)
	where := strings.Join(target, " ")
	far := at.remote || at.container || production.MatchString(where) || host != "" && host != "localhost" && !strings.HasPrefix(host, "127.") && host != "::1" && host[0] != '/' && host[0] != '$'
	for _, t := range target {
		far = far || remoteURL.MatchString(t) && !localURL.MatchString(t)
	}
	if far && !forTests.MatchString(where) && writesSQL(strings.Join(sql, ";\n")) {
		if at.container { // free in a container that the script itself started
			w.add(Database, at.name)
		} else {
			w.add(Database)
		}
	}
}

var (
	sqlText   = regexp.MustCompile(`(?s)--[^\n]*|\b[eE]'(?:[^'\\]|\\.|'')*'|/\*.*?\*/|'(?:[^']|'')*'`)
	sqlDollar = regexp.MustCompile(`\$([A-Za-z_]\w*)?\$`)
	sqlMeta   = regexp.MustCompile(`(?m)^[ \t]*\\[^\n]*$`)
	sqlWrite  = regexp.MustCompile(`(?i)^(INSERT|UPDATE|DELETE|ALTER|DROP|TRUNCATE|CREATE|GRANT|REVOKE|MERGE)\b`)
	sqlTemp   = regexp.MustCompile(`(?i)^CREATE\s+(?:LOCAL\s+|GLOBAL\s+)?TEMP(?:ORARY)?\s+(?:TABLE|VIEW)\s+(?:IF\s+NOT\s+EXISTS\s+)?"?([\w.]+)`)
	sqlTarget = regexp.MustCompile(`(?i)^(?:INSERT\s+INTO|UPDATE|DELETE\s+FROM|TRUNCATE(?:\s+TABLE)?|ALTER\s+TABLE|DROP\s+(?:TABLE|VIEW)(?:\s+IF\s+EXISTS)?|CREATE\s+(?:UNIQUE\s+)?INDEX\b.*?\bON)\s+(?:ONLY\s+)?"?([\w.]+)`)
	sqlInWith = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|DELETE\s+FROM|UPDATE\s+(ONLY\s+)?["\w.]+(\s+(AS\s+)?\w+)?\s+SET|MERGE\s+INTO)\b`)
	sqlEnds   = regexp.MustCompile(`(?i)\bpg_(terminate|cancel)_backend\s*\(`)
	sqlRun    = regexp.MustCompile(`(?i)^EXPLAIN\s*(\([^)]*\bANALYZE\b(\s+(TRUE|ON|1))?\s*[,)][^)]*\)?|(VERBOSE\s+)?ANALY[ZS]E\b(\s+VERBOSE)?)\s*`)
	sqlCopyIn = regexp.MustCompile(`(?is)^COPY\s+[^(\s].*\bFROM\b`)
	sqlBody   = regexp.MustCompile(`(?i)(^|\b(BEGIN|THEN|ELSE|LOOP|EXECUTE)\s+|;\s*)(INSERT\s+INTO|UPDATE\s|DELETE\s+FROM|ALTER\s|DROP\s|TRUNCATE\s|CREATE\s)`)
)

// writesSQL says whether sql changes something, or ends somebody's work. What it takes back itself changes nothing.
func writesSQL(sql string) bool {
	sql = sqlMeta.ReplaceAllString(sql, "")
	clean := sqlText.ReplaceAllString(dollarQuoted(sql), " ")
	if sqlEnds.MatchString(clean) {
		return true
	}
	writes, kept, inside := false, false, false
	temp := map[string]bool{}
	for _, st := range strings.Split(clean, ";") {
		st = strings.TrimSpace(st)
		word, _, _ := strings.Cut(strings.ToUpper(strings.Join(strings.Fields(st), " ")), " ")
		switch word {
		case "BEGIN", "START":
			inside, writes = true, false
			continue
		case "COMMIT", "END":
			kept, inside, writes = kept || writes, false, false
			continue
		case "ROLLBACK", "ABORT":
			if !strings.Contains(strings.ToUpper(st), " TO ") {
				inside, writes = false, false
			}
			continue
		}
		if m := sqlRun.FindString(st); m != "" {
			st = strings.TrimSpace(st[len(m):])
		}
		if m := sqlTemp.FindStringSubmatch(st); m != nil {
			temp[strings.ToLower(m[1])] = true
			continue
		}
		if m := sqlTarget.FindStringSubmatch(st); m != nil && (temp[strings.ToLower(m[1])] || strings.HasPrefix(strings.ToLower(m[1]), "pg_temp.")) {
			continue
		}
		w := sqlWrite.MatchString(st) || sqlCopyIn.MatchString(st) || word == "WITH" && sqlInWith.MatchString(st) || word == "DO" && sqlBody.MatchString(st)
		if w && !inside {
			kept = true
		}
		writes = writes || w
	}
	return kept || writes && inside // a transaction left open is taken back too, but nobody means to leave it
}

// dollarQuoted takes $$ texts out of sql, but for the body of a DO, whose statements it leaves without their semicolons' effect.
func dollarQuoted(sql string) string {
	var b strings.Builder
	for {
		open := sqlDollar.FindStringIndex(sql)
		if open == nil {
			break
		}
		tag := sql[open[0]:open[1]]
		n := strings.Index(sql[open[1]:], tag)
		if n < 0 {
			break
		}
		before := sql[:open[0]]
		b.WriteString(before)
		fields := strings.Fields(before)
		if len(fields) > 0 && strings.EqualFold(fields[len(fields)-1], "DO") {
			body := sqlText.ReplaceAllString(sql[open[1]:open[1]+n], " ")
			b.WriteString(" " + strings.Join(strings.FieldsFunc(body, func(r rune) bool { return r == ';' }), " LOOP "))
		} else {
			b.WriteString(" ''")
		}
		sql = sql[open[1]+n+len(tag):]
	}
	b.WriteString(sql)
	return b.String()
}
