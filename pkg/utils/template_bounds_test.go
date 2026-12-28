package utils

import (
	"errors"
	"fmt"
	htmltemplate "html/template"
	"math"
	"math/rand/v2"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"
	"unicode/utf8"
)

// boundedFuncs are the functions of the map whose result was looked at for
// what it can grow to. Add a new one here only after giving it a bound.
var boundedFuncs = strings.Fields(`add alertEntries and append codeBlock codeSpan contains default dict entriesLeftOut entriesNote env eq escapeHTML escapeLark escapeSlack escapeTeams
	fields format formatTime gt html include index join js larkCode len linkURL list listOf lower lt markdownURL ne not now or print printf println regexMatch replace replaceAll slackURL slice split
	renderStep stringSlice timeLayout describeAlert describeAlerts describeEach alertStatus title toString trimPrefix trimSuffix truncate twoDecimals upper urlquery verdictLabel
	escapeSlackPlain escapeLarkPlain escapeMarkdown escapeTelegram slackCode markdownCodeBlock telegramCode larkCodeBlock`)

// hostile are the values an alert of 1 MB can hold in any of its fields.
func hostile() map[string]interface{} {
	const size = 1 << 20
	values := map[string]interface{}{}
	for _, unit := range []string{":", ",", " ", "\n", "/", "|", ".", "-", "&", "&amp;", "<a", "<", "`", "*", "_", "%", "%s", "%[1]s", "%[1]999999s", "%1000000d", "(", "a*", "\\", "\"", "'", "\x00", "\x1f", "\xff", "\u0130", "é", "🔥", "x"} {
		values[fmt.Sprintf("text of %q", unit)] = strings.Repeat(unit, size/len(unit))
	}
	for name, item := range map[string]interface{}{"numbers": 0.0, "nulls": nil, "texts": "", "lists": []interface{}{}, "objects": map[string]interface{}{}} {
		list, wide := make([]interface{}, size/3), map[string]interface{}{}
		for i := range list {
			list[i] = item
		}
		for i := range size / 12 {
			wide[fmt.Sprint(i)] = item
		}
		values["list of "+name], values["object of "+name] = list, wide
	}
	values["list of long texts"] = slices.Repeat([]interface{}{strings.Repeat("x", 10<<10)}, 100)
	return values
}

// argumentsFor are lists of arguments for fn: each with hostile in one place
// and plain in the others, and one with it in every place.
func argumentsFor(fn reflect.Type, hostile interface{}) (all [][]reflect.Value) {
	count := fn.NumIn()
	if fn.IsVariadic() {
		count += 1
	}
	for at := -1; at < count; at++ {
		args, used := make([]reflect.Value, count), false
		for i := range args {
			in := fn.In(min(i, fn.NumIn()-1))
			if fn.IsVariadic() && i >= fn.NumIn()-1 {
				in = in.Elem()
			}
			if value := reflect.ValueOf(hostile); (at < 0 || at == i) && value.Type().AssignableTo(in) {
				args[i], used = value, true
				continue
			}
			var plain interface{}
			switch in {
			case reflect.TypeFor[string](), reflect.TypeFor[interface{}]():
				plain = ":"
			case reflect.TypeFor[int]():
				plain = 5
			case reflect.TypeFor[[]interface{}]():
				plain = []interface{}{"a", "b"}
			case reflect.TypeFor[[]string]():
				plain = []string{"a", "b"}
				if text, ok := hostile.(string); ok && at < 0 {
					plain = strings.SplitN(text, text[:1], 100000)
				}
			default:
				return nil
			}
			args[i] = reflect.ValueOf(plain)
		}
		if used {
			all = append(all, args)
		}
	}
	return all
}

// No function a template can call makes much of a large value: it takes little
// memory for one call, and a template that calls it again and again is ended.
func TestEveryTemplateFunctionIsBounded(t *testing.T) {
	const budget = 6 << 20
	funcs := GetTemplateFuncMaps()
	for name := range funcs {
		if !slices.Contains(boundedFuncs, name) {
			t.Errorf("%s is new: bound what one call and one render of it can take, then add it to boundedFuncs", name)
		}
	}
	for _, name := range boundedFuncs {
		if funcs[name] == nil {
			t.Errorf("%s is not in the map; the one of text/template has no bound", name)
		}
	}
	type worst struct {
		bytes uint64
		value string
	}
	most := map[string]worst{}
	for value, hostile := range hostile() {
		for name, f := range funcs {
			fn := reflect.ValueOf(f)
			for _, args := range argumentsFor(fn.Type(), hostile) {
				// Each call is the first of its render.
				call := reflect.ValueOf(GetTemplateFuncMaps()[name])
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				func() {
					defer func() { _ = recover() }() // a template turns it into an error
					call.Call(args)
				}()
				runtime.ReadMemStats(&after)
				if used := after.TotalAlloc - before.TotalAlloc; used > most[name].bytes {
					most[name] = worst{used, value}
				}
			}
		}
	}
	for name, worst := range most {
		t.Logf("%6d KB %s of a %s", worst.bytes>>10, name, worst.value)
		if worst.bytes > budget {
			t.Errorf("%s of a %s takes %d MB", name, worst.value, worst.bytes>>20)
		}
	}
}

// A render ends once its functions have made too much, and so does one that
// adds to a text over and over.
func TestARenderIsBounded(t *testing.T) {
	data := map[string]interface{}{"text": strings.Repeat("a:", 1<<19), "many": make([]int, 100000)}
	for _, body := range []string{
		`{{ range .many }}{{ $x := upper $.text }}{{ end }}`, `{{ range .many }}{{ $x := split $.text ":" }}{{ end }}`, `{{ range .many }}{{ $x := escapeSlack $.text }}{{ end }}`,
		`{{ range .many }}{{ $x := printf "%v%v" $.text $.text }}{{ end }}`, `{{ $s := "ab" }}{{ range .many }}{{ $s = add $s $s }}{{ end }}`, `{{ range .many }}{{ $x := stringSlice (list $.text) }}{{ end }}`,
		`{{ range .many }}{{ $x := html $.text }}{{ end }}`, `{{ range .many }}{{ $x := regexMatch (printf "%v" $.text) "a" }}{{ end }}`,
	} {
		tmpl := template.Must(template.New("t").Funcs(GetTemplateFuncMaps()).Parse(body))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var out strings.Builder
		err := tmpl.Execute(&out, data)
		runtime.ReadMemStats(&after)
		if used := after.TotalAlloc - before.TotalAlloc; err == nil || used > 60<<20 {
			t.Errorf("%s takes %d MB and ends with %v", body, used>>20, err)
		}
	}
}

// renderWith renders body with these bounds, as a message is rendered.
func renderWith(t *testing.T, bounds *renderBounds, body string, data interface{}) (string, error) {
	t.Helper()
	tmpl := template.Must(template.New("t").Funcs(templateFuncs(bounds)).Parse(body))
	for _, each := range tmpl.Templates() {
		BoundLoops(each.Tree)
	}
	var out strings.Builder
	err := tmpl.Execute(&out, data)
	return out.String(), err
}

// A loop that reads or copies a whole alert again and again is ended by the
// work it does, with a clock that stands still.
func TestTheWorkOfARenderIsBounded(t *testing.T) {
	const entries = 49000
	at := time.Now()
	many := make([]interface{}, entries)
	for i := range many {
		many[i] = map[string]interface{}{}
	}
	data := map[string]interface{}{"many": many, "text": strings.Repeat("a", 200_000), "typed": make([]string, entries), "texts": map[string]string{"a": "b"}}
	for i := range entries {
		data["texts"].(map[string]string)[fmt.Sprint(i)] = "x"
	}
	for _, body := range []string{
		"append $list 1", "alertEntries $.many", "entriesNote $.many", "entriesLeftOut $.many", `regexMatch "a+b" $.text`, `contains $.text "b"`, "listOf $.typed", "fields $.texts",
		`replace $.text "b" "c"`, `split $.text "b"`, "eq $.text $.text", "ne $.many $.many", "describeAlerts $.many", "describeEach $.many",
	} {
		bounds := newRenderBounds(maxFieldText)
		bounds.now = func() time.Time { return at }
		// Only the work ends it; a part of the budget shows that in less time.
		bounds.left, bounds.work = math.MaxInt, maxRenderWork/10
		passes := 0
		data["pass"] = func() string { passes++; return "" }
		_, err := renderWith(t, bounds, `{{ $list := .many }}{{ range $.many }}{{ call $.pass }}{{ $x := `+body+` }}{{ end }}`, data)
		if !errors.Is(err, ErrTemplateTooLarge) || passes == entries {
			t.Errorf("%s: %d of %d passes, then %v", body, passes, entries, err)
		}
	}
}

// What a render does in methods of its values, or by using itself, no function
// sees. Its time ends it.
func TestTheTimeOfARenderIsBounded(t *testing.T) {
	for _, body := range []string{
		`{{ range .many }}{{ call $.pass }}{{ $x := $.at.Format $.layout }}{{ end }}`,
		`{{ if true }}{{ with .many }}{{ range . }}{{ range . }}{{ else }}{{ range $.many }}{{ call $.pass }}{{ end }}{{ end }}{{ end }}{{ end }}{{ end }}`,
		`{{ define "again" }}{{ call .pass }}{{ template "again" . }}{{ template "again" . }}{{ end }}{{ template "again" . }}`,
	} {
		bounds, passes, at := newRenderBounds(maxFieldText), 0, time.Now()
		bounds.now = func() time.Time { return at }
		data := map[string]interface{}{"many": make([][]int, 5000), "at": at, "layout": "2006", "pass": func() string {
			passes++
			at = at.Add(MaxRenderTime / 10)
			return ""
		}}
		if _, err := renderWith(t, bounds, body, data); !errors.Is(err, ErrTemplateTooSlow) || passes != 11 {
			t.Errorf("%s: %d passes, then %v", body, passes, err)
		}
	}
}

// Making an expression costs more than its use on a short text, so many of them
// end a render that reads next to nothing.
func TestTheWorkOfMakingExpressionsIsBounded(t *testing.T) {
	bounds := newRenderBounds(maxFieldText)
	bounds.now = func() time.Time { return time.Time{} }
	if _, err := bounds.regexMatch("(a{1,30}){30}b", ""); err != nil || maxRenderWork-bounds.work < 500*900 {
		t.Errorf("%d work, %v", maxRenderWork-bounds.work, err)
	}
	made := 0
	for ; made < 5000; made++ {
		if _, err := bounds.regexMatch(fmt.Sprintf("(a{1,30}){30}%d", made), ""); err != nil {
			if !errors.Is(err, ErrTemplateTooLarge) {
				t.Error(err)
			}
			break
		}
	}
	if most := maxRenderWork / (500 * 900); made > most {
		t.Errorf("%d expressions were made, %d can be paid for", made, most)
	}
}

// The work of an expression grows with its repeats, not with how short it is
// written, and an expression reads only the start of a very long text.
func TestTheWorkOfAnExpressionIsBounded(t *testing.T) {
	match := func(pattern, text string) (bool, int, error) {
		bounds := newRenderBounds(maxFieldText)
		bounds.now = func() time.Time { return time.Time{} }
		found, err := bounds.regexMatch(pattern, text)
		return found, maxRenderWork - bounds.work, err
	}
	for pattern, size := range map[string]int{strings.Repeat(".{0,1000}", 20): 20000, "(a{1,30}){30}b": 900, "(((x{5}){5}){5}){5}": 625, "(?i)[[:alpha:]]{500,}c": 500} {
		if _, work, err := match(pattern, "a short text"); err == nil && work < size*len("a short text") {
			t.Errorf("%s: %d work", pattern, work)
		}
	}
	if _, _, err := match(strings.Repeat(".{0,1000}", 20), strings.Repeat("ab ", 1<<12)); !errors.Is(err, ErrTemplateTooLarge) {
		t.Errorf("counted repeats read a long text: %v", err)
	}
	for text, want := range map[string]bool{strings.Repeat("x", 200<<10) + "ERROR": true, strings.Repeat("x", 1<<20) + "ERROR": false} {
		if found, work, err := match("(?i)error", text); found != want || err != nil || work > maxRenderWork/10 {
			t.Errorf("%d bytes: %v, %d work, %v", len(text), found, work, err)
		}
	}
	for _, pattern := range []string{"(", "a{1001}", strings.Repeat("(", 990)} {
		if found, _, err := match(pattern, "a"); found || err != nil {
			t.Errorf("%.20s: %v, %v", pattern, found, err)
		}
	}
}

// The layout of a time is short in every form a template can write it, and a
// normal one gives what it always did.
func TestTheLayoutOfATimeIsBounded(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	long := strings.Repeat("2006 ", 40000)
	for _, body := range []string{
		"{{ .at.Format LAYOUT }}", "{{ LAYOUT | .at.Format }}", "{{ $at := .at }}{{ $at.Format LAYOUT }}", "{{ .in.at.UTC.Format LAYOUT }}", "{{ (.at.Add 0).Format LAYOUT }}", "{{ (.at.Add 0).UTC.Format LAYOUT }}",
		"{{ with .at.Format LAYOUT }}{{ . }}{{ end }}", "{{ if .at.Format LAYOUT }}{{ $.at.Format LAYOUT | printf \"%s\" }}{{ end }}", "{{ printf \"%s\" (.at.Format LAYOUT) }}", "{{ range list (.at.Format LAYOUT) }}{{ . }}{{ end }}",
		`{{ define "x" }}{{ . }}{{ end }}{{ template "x" (.at.Format LAYOUT) }}`, `{{ define "x" }}{{ . }}{{ end }}{{ template "x" .at.Format LAYOUT }}`, "{{ .at.Format (LAYOUT) | print }}",
	} {
		data := map[string]interface{}{"at": at, "long": long, "short": "2006-01-02", "in": map[string]interface{}{"at": at}}
		// The root of a loop or a with is $.
		if got, err := renderWith(t, newRenderBounds(maxFieldText), strings.ReplaceAll(body, "LAYOUT", "$.short"), data); err != nil || got != "2026-01-02" {
			t.Errorf("%s gives %q, %v", body, got, err)
		}
		if got, err := renderWith(t, newRenderBounds(maxFieldText), strings.ReplaceAll(body, "LAYOUT", "$.long"), data); err != nil || len(got) != maxTimeText {
			t.Errorf("%s gives %d bytes, %v", body, len(got), err)
		}
	}
	// A condition shows nothing of its text, but makes it.
	for _, block := range []string{"if", "with"} {
		bounds := newRenderBounds(maxFieldText)
		if _, err := renderWith(t, bounds, "{{ "+block+" .at.Format .long }}{{ end }}", map[string]interface{}{"at": at, "long": long}); err != nil || maxRenderWork-bounds.work < 5*maxTimeText {
			t.Errorf("%s: the layout is not bounded (%v)", block, err)
		}
	}
	// A Format that is not a time's keeps its arguments.
	if got, err := renderWith(t, newRenderBounds(maxFieldText), `{{ .own.Format 7 "a" }}`, map[string]interface{}{"own": ownFormat{}}); err != nil || got != "7 a" {
		t.Errorf("%q, %v", got, err)
	}
	if _, err := renderWith(t, newRenderBounds(maxFieldText), `{{ .at.Format 7 }}`, map[string]interface{}{"at": at}); err == nil {
		t.Error("a layout that is a number is taken")
	}
}

type ownFormat struct{}

func (ownFormat) Format(n int, s string) string { return fmt.Sprint(n, " ", s) }

// What bounds a loop shows nothing and changes no loop.
func TestBoundedLoopsShowTheSame(t *testing.T) {
	const body = `{{ define "row" }}<b>{{ .n }}</b>{{ end }}{{ define "none" }}{{ end }}` +
		`{{ range $i, $x := .list }}{{ if eq $i 1 }}{{ continue }}{{ end }}{{ if eq $i 3 }}{{ break }}{{ end }}<a title="{{ range $.list }}{{ . }}{{ end }}">{{ $i }}{{ $x }}</a>{{ else }}none{{ end }}` +
		`{{ range .empty }}x{{ else }}{{ range .list }}{{ . }}{{ end }}{{ end }}{{ with .list }}{{ range . }}{{ template "row" $ }}{{ end }}{{ end }}{{ template "none" }}<script>var a = [{{ range .list }}{{ . }},{{ end }}];</script>`
	data := map[string]interface{}{"list": []interface{}{1, "b", 3, 4}, "empty": []interface{}{}, "n": "<n>"}
	var plain, page strings.Builder
	if err := template.Must(template.New("t").Funcs(GetTemplateFuncMaps()).Parse(body)).Execute(&plain, data); err != nil {
		t.Fatal(err)
	}
	if got, err := renderWith(t, newRenderBounds(maxFieldText), body, data); err != nil || got != plain.String() {
		t.Errorf("%v\n got %s\nwant %s", err, got, plain.String())
	}
	tmpl := htmltemplate.Must(htmltemplate.New("t").Funcs(GetTemplateFuncMaps()).Parse(body))
	if err := htmltemplate.Must(tmpl.Clone()).Execute(&page, data); err != nil {
		t.Fatal(err)
	}
	for _, each := range tmpl.Templates() {
		BoundLoops(each.Tree)
	}
	var got strings.Builder
	if err := tmpl.Execute(&got, data); err != nil || got.String() != page.String() {
		t.Errorf("%v\n got %s\nwant %s", err, got.String(), page.String())
	}
}

// A mail's functions make longer lists than those of a chat message.
func TestAMailSplitsALongText(t *testing.T) {
	text := strings.Repeat("a\n", 3000)
	for limit, want := range map[int]int{maxFieldText: maxListParts, 1 << 20: 3001} {
		funcs := TemplateFuncs(limit)
		parts, err := funcs["split"].(func(string, string) ([]string, error))(text, "\n")
		if err != nil || len(parts) != want {
			t.Errorf("%d parts, %v; want %d", len(parts), err, want)
		}
	}
}

// Each match of a replacement can bring in a long text.
func TestReplacingManyMatchesIsBounded(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := GetTemplateFuncMaps()["replace"].(func(string, string, string) (string, error))(strings.Repeat(":", 1<<20), ":", strings.Repeat("x", 1000))
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; err != nil || used > 6<<20 || got != strings.Repeat("x", maxFieldText) {
		t.Errorf("takes %d MB for %d bytes, %v", used>>20, len(got), err)
	}
}

// A text that is already one is not cut, so that a search in it finds its end.
func TestToStringKeepsALongText(t *testing.T) {
	var out strings.Builder
	err := template.Must(template.New("t").Funcs(GetTemplateFuncMaps()).Parse(`{{ regexMatch "FATAL$" (toString .) }}`)).Execute(&out, strings.Repeat("a", 3*maxFieldText)+"FATAL")
	if err != nil || out.String() != "true" {
		t.Errorf("%s, %v", out.String(), err)
	}
}

// Within their bounds the functions return the whole result.
func TestBoundsDoNotChangeOrdinaryResults(t *testing.T) {
	now := time.Now()
	data := map[string]interface{}{"n": nil, "s": "a:b::c %d <x> é\n", "f": 1.5, "i": 7, "b": true, "l": []interface{}{"a", nil, 2.0, []interface{}{}}, "m": map[string]interface{}{"z": 1.0, "a": nil, "k": map[string]interface{}{"x": "y"}}, "ss": []string{"q", "r"}, "ms": map[string]string{"b": "1", "a": "2"}, "t": now}
	for body, want := range map[string]string{
		`{{ range split .s ":" }}[{{ . }}]{{ end }}`: "[a][b][][c %d <x> é\n]", `{{ len (split "" ":") }}`: "1", `{{ range split "añb" "" }}[{{ . }}]{{ end }}`: "[a][ñ][b]",
		`{{ join .ss ", " }}|{{ join (stringSlice .l) "," }}`: "q, r|a,,2,[]", `{{ replace .s ":" "--" }}`: "a--b----c %d <x> é\n", `{{ replaceAll "ab" "" "-" }}`: "-a-b-",
		`{{ printf "%5d|%-4s|%q|%.2f|%v|%v|%%|%[1]d" .i "x" .ss .f .l .m }}`:                                          fmt.Sprintf("%5d|%-4s|%q|%.2f|%v|%v|%%|%[1]d", 7, "x", []string{"q", "r"}, 1.5, data["l"], data["m"]),
		`{{ printf "%d %s" .i }}{{ printf "x" .i }}{{ printf "%*d" 5 .i }}`:                                           "7 %!s(MISSING)" + "x%!(EXTRA int=7)" + "    7",
		`{{ toString .n }}{{ toString .m }}{{ toString .l }}{{ toString .ms }}{{ toString .ss }}{{ toString .t }}`:    fmt.Sprint(data["m"]) + fmt.Sprint(data["l"]) + fmt.Sprint(data["ms"]) + fmt.Sprint(data["ss"]) + fmt.Sprint(now),
		`{{ print .s .i .f "a" "b" }}{{ println .i "x" }}{{ html "<" .i }}{{ js "'\n" }}`:                             fmt.Sprint(data["s"], 7, 1.5, "a", "b") + "7 x\n" + template.HTMLEscaper("<", 7) + template.JSEscapeString("'\n"),
		`{{ printf "100%% 123456789 %s" "x" }}{{ printf "arn 123456789012 %s" "x" }}{{ replace "aé" "" "-" }}`:        "100% 123456789 xarn 123456789012 x-a-é-",
		`{{ urlquery "a b&c" }}{{ title "hello world" }}{{ upper "aé" }}{{ lower "AÉ" }}{{ add 1 2 }}{{ add "a" 2 }}`: "a+b%26cHello WorldAÉaé3a2",
		`{{ regexMatch "(?i)ERR" "an error" }}{{ regexMatch "(" "(" }}{{ escapeHTML .n }}{{ escapeHTML .l }}`:         "truefalse[a &lt;nil&gt; 2 []]",
		`{{ format "2006-01-02" "2026-01-02T03:04:05Z" }}{{ formatTime "x" }}{{ formatTime "2026-01-02T03:04:05Z" }}`: "2026-01-02Invalid time2026-01-02 03:04:05",
	} {
		var out strings.Builder
		if err := template.Must(template.New("t").Funcs(GetTemplateFuncMaps()).Parse(body)).Execute(&out, data); err != nil || out.String() != want {
			t.Errorf("%s:\n got %q (%v)\nwant %q", body, out.String(), err, want)
		}
	}
}

// A result over its bound is the start of the whole one.
func TestABoundedResultIsTheStartOfTheWhole(t *testing.T) {
	long, list := strings.Repeat("a&b:%", 40000), make([]interface{}, 200000)
	for body, whole := range map[string]string{
		`{{ replace .s "a" "xyz" }}`: strings.ReplaceAll(long, "a", "xyz"), `{{ replace .s "" "-" }}`: strings.ReplaceAll(long, "", "-"), `{{ upper .s }}`: strings.ToUpper(long),
		`{{ join (split .s ":") "; " }}`: strings.Join(strings.SplitN(long, ":", 1000), "; "), `{{ printf "<%s|%v>" "x" .l }}`: fmt.Sprintf("<%s|%v>", "x", list), `{{ print "x" .s .l }}`: fmt.Sprint("x", long, list),
		`{{ html .s }}`: template.HTMLEscaper(long), `{{ add "x" .s }}`: "x" + long, `{{ toString .l }}`: fmt.Sprint(list), `{{ printf "%s%s" .s .s }}`: long + long,
	} {
		var out strings.Builder
		if err := template.Must(template.New("t").Funcs(GetTemplateFuncMaps()).Parse(body)).Execute(&out, map[string]interface{}{"s": long, "l": list}); err != nil {
			t.Fatal(body, err)
		}
		if got := out.String(); len(got) < maxFieldText-utf8.UTFMax || len(got) > maxFieldText || !strings.HasPrefix(whole, got) {
			t.Errorf("%s gives %d bytes: %.60q", body, len(got), got)
		}
	}
}

func TestReferencesAndTagsAreFound(t *testing.T) {
	reference, tag := regexp.MustCompile(`^&(?:#[0-9]{1,8}|#x[0-9a-fA-F]{1,6}|[a-zA-Z]{2,8});`), regexp.MustCompile(`<(/?[a-zA-Z])`)
	random := rand.New(rand.NewPCG(3, 4))
	found := 0
	for range 200000 {
		text := []byte("&")
		for range random.IntN(12) {
			text = append(text, "&#x;;aGf19</<"[random.IntN(13)])
		}
		if got, want := referenceLen(string(text)), len(reference.Find(text)); got != want {
			t.Fatalf("%s: %d, want %d", text, got, want)
		} else if got > 0 {
			found++
		}
		if got, want := LarkCode(string(text)), string(tag.ReplaceAll(text, []byte("< $1"))); got != want {
			t.Fatalf("%s: %q, want %q", text, got, want)
		}
	}
	for text, want := range map[string]int{"": 0, "x;": 0, "&#99999999;": 11, "&#999999999;": 0, "&#x1F525;": 9, "&#x1234567;": 0, "&abcdefgh;": 10, "&abcdefghi;": 0, "&a;": 0} {
		if got := referenceLen(text); got != want {
			t.Errorf("%q: %d, want %d", text, got, want)
		}
	}
	if found == 0 {
		t.Error("no reference was tried")
	}
}

// textOf writes any value as fmt does, up to its limit. Only a missing value is
// an empty text.
func TestTextOfIsLikeFmt(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	var value func(depth int) interface{}
	value = func(depth int) interface{} {
		switch n := random.IntN(10); {
		case n < 2 && depth > 0:
			list := make([]interface{}, random.IntN(4))
			for i := range list {
				list[i] = value(depth - 1)
			}
			return list
		case n < 4 && depth > 0:
			fields := map[string]interface{}{}
			for range random.IntN(4) {
				fields[fmt.Sprint(random.IntN(50))] = value(depth - 1)
			}
			return fields
		case n < 5:
			return nil
		case n < 6:
			return random.Float64() * 1e9
		case n < 7:
			return random.IntN(2) == 0
		case n < 8:
			return []string{"a", "é"}
		default:
			return "té " + fmt.Sprint(n)
		}
	}
	for range 5000 {
		v := value(4)
		want := fmt.Sprint(v)
		if v == nil {
			want = ""
		}
		if got := textOf(v, 1<<20); got != want {
			t.Fatalf("%#v reads %q, want %q", v, got, want)
		}
		limit := random.IntN(len(want) + 3)
		if got := textOf(v, limit); len(got) > limit || !strings.HasPrefix(want, got) || len(got) < min(limit, len(want))-3 {
			t.Fatalf("%d bytes of %q are %q", limit, want, got)
		}
	}
}
