package utils

import (
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/url"
	"reflect"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"text/template/parse"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// An alert is text from outside, and a template can hand any of it to any
// function. The functions that build something from their arguments are in this
// file: each gives back a bounded result for one call, and all calls of one
// render together are bounded too.

const (
	// maxFieldText is how much of one value a chat message uses: more than any
	// chat channel shows, whatever the characters.
	maxFieldText = 64 << 10
	// maxListParts is the most entries a function puts into a list of a chat
	// message.
	maxListParts = 1000
	// maxMailListParts is the same for a mail, which shows all of an alert.
	maxMailListParts = 100 * maxListParts
	// maxAppendedParts is the longest list that append makes longer.
	maxAppendedParts = 10 * maxListParts
	// minRenderBudget and maxFullResults bound what the functions of one render
	// make together: so many bytes, or so many results of the full length.
	minRenderBudget = 8 << 20
	maxFullResults  = 32
	// maxRenderWork bounds what the functions of one render read and copy, in
	// about the nanoseconds it takes. MaxRenderTime ends a render whose work was
	// not foreseen. It leaves a Versus with very little CPU time for any normal
	// alert.
	maxRenderWork = 1 << 30
	MaxRenderTime = 10 * time.Second
	// maxPatternBytes is the longest regular expression. A longer one matches
	// nothing.
	maxPatternBytes = 1000
	// maxPatterns is how many regular expressions a render keeps.
	maxPatterns = 100
	// maxMatchText is how much of a text a regular expression reads.
	maxMatchText = 256 << 10
)

// ErrTemplateTooLarge ends a template whose functions made more than one
// message can use, or read more for it than an alert can wait for.
var ErrTemplateTooLarge = errors.New("the template makes or reads too much for one message")

// ErrTemplateTooSlow ends a template that was not done in time. The cause can be
// a Versus with too little CPU as well as the template.
var ErrTemplateTooSlow = errors.New("the template took too long")

// renderBounds is the budget of one render.
type renderBounds struct {
	text     int // the longest text of one call
	parts    int // the longest list of one call
	left     int // what all further calls may make
	work     int // what all further calls may read and copy
	now      func() time.Time
	end      time.Time
	patterns map[string]pattern
}

// pattern is a compiled regular expression, or nil for one that is not valid.
type pattern struct {
	*regexp.Regexp
	size int
}

// newRenderBounds is the budget of a render that uses at most text bytes of one
// value. Its time starts with its first loop or function.
func newRenderBounds(text int) *renderBounds {
	r := &renderBounds{text: text, parts: maxListParts, left: max(minRenderBudget, maxFullResults*text), work: maxRenderWork, now: time.Now, patterns: map[string]pattern{}}
	if text > maxFieldText {
		r.parts = maxMailListParts
	}
	return r
}

// take records a result of n bytes.
func (r *renderBounds) take(n int) error {
	r.left -= n + 64
	return r.step()
}

// spend records work. A function that returns no error leaves it to the next
// step to end the render.
func (r *renderBounds) spend(n int) { r.work = max(r.work-n, -1) }

// step ends a render whose budget or time is used up.
func (r *renderBounds) step() error {
	now := r.now()
	if r.end.IsZero() {
		r.end = now.Add(MaxRenderTime)
	}
	if r.spend(250); r.left < 0 || r.work < 0 {
		return ErrTemplateTooLarge
	}
	if now.After(r.end) {
		return ErrTemplateTooSlow
	}
	return nil
}

// layout is the layout of a time, as long as one can be.
func (r *renderBounds) layout(v interface{}) interface{} {
	if s, ok := v.(string); ok {
		s = FirstBytes(s, maxTimeText)
		r.spend(5 * len(s))
		return s
	}
	return v
}

// stepName and layoutName are the functions that BoundLoops puts into a
// template.
const (
	stepName   = "renderStep"
	layoutName = "timeLayout"
)

// BoundLoops lets the budget of a render end each template and each pass of a
// loop, whatever the loop does, and bounds the layout that a time gets in its
// Format method. The template is one parsed with TemplateFuncs.
func BoundLoops(tree *parse.Tree) {
	if tree == nil || tree.Root == nil || parse.IsEmptyTree(tree.Root) {
		return
	}
	// A variable shows nothing, wherever in a page it is set.
	step, err := parse.Parse(stepName, "{{ $"+stepName+" := "+stepName+" }}", "", "", map[string]interface{}{stepName: func() error { return nil }})
	if err != nil {
		return
	}
	begin := func(list *parse.ListNode) {
		if list != nil {
			list.Nodes = append([]parse.Node{step[stepName].Root.Nodes[0].Copy()}, list.Nodes...)
		}
	}
	var visit func(list *parse.ListNode)
	visit = func(list *parse.ListNode) {
		if list == nil {
			return
		}
		for _, node := range list.Nodes {
			switch node := node.(type) {
			case *parse.ActionNode:
				boundLayouts(node.Pipe)
			case *parse.TemplateNode:
				boundLayouts(node.Pipe)
			case *parse.IfNode:
				boundLayouts(node.Pipe)
				visit(node.List)
				visit(node.ElseList)
			case *parse.WithNode:
				boundLayouts(node.Pipe)
				visit(node.List)
				visit(node.ElseList)
			case *parse.RangeNode:
				boundLayouts(node.Pipe)
				visit(node.List)
				visit(node.ElseList)
				begin(node.List)
			}
		}
	}
	visit(tree.Root)
	begin(tree.Root)
}

// boundLayouts makes x.Format y of a pipeline x.Format (timeLayout y), and does
// the same for a layout that is piped in.
func boundLayouts(pipe *parse.PipeNode) {
	if pipe == nil {
		return
	}
	bound := func() *parse.CommandNode {
		return &parse.CommandNode{NodeType: parse.NodeCommand, Args: []parse.Node{parse.NewIdentifier(layoutName).SetTree(nil).SetPos(pipe.Pos)}}
	}
	cmds := make([]*parse.CommandNode, 0, len(pipe.Cmds))
	for i, cmd := range pipe.Cmds {
		var path []string
		for _, arg := range cmd.Args {
			switch arg := arg.(type) {
			case *parse.PipeNode:
				boundLayouts(arg)
			case *parse.ChainNode:
				if inner, ok := arg.Node.(*parse.PipeNode); ok {
					boundLayouts(inner)
				}
			}
		}
		switch method := cmd.Args[0].(type) {
		case *parse.FieldNode:
			path = method.Ident
		case *parse.ChainNode:
			path = method.Field
		case *parse.VariableNode:
			path = method.Ident[1:]
		}
		if len(path) > 0 && path[len(path)-1] == "Format" {
			for j, arg := range cmd.Args[1:] {
				layout := bound()
				layout.Args = append(layout.Args, arg)
				cmd.Args[j+1] = &parse.PipeNode{NodeType: parse.NodePipe, Pos: arg.Position(), Line: pipe.Line, Cmds: []*parse.CommandNode{layout}}
			}
			if i > 0 {
				cmds = append(cmds, bound())
			}
		}
		cmds = append(cmds, cmd)
	}
	pipe.Cmds = cmds
}

// reads is the work of reading the text or the entries of values once.
func reads(values ...interface{}) int {
	n := 0
	for _, v := range values {
		switch v := v.(type) {
		case string:
			n += len(v)
		default:
			if list := reflect.ValueOf(v); list.Kind() == reflect.Slice || list.Kind() == reflect.Map {
				n += 50 * list.Len()
			}
		}
	}
	return n
}

// give is a result of at most the length of one text.
func (r *renderBounds) give(text string) (string, error) {
	text = FirstBytes(text, r.text)
	return text, r.take(len(text))
}

// textFunc is f for text of a bounded length.
func (r *renderBounds) textFunc(f func(string) string) func(string) (string, error) {
	return func(s string) (string, error) { return r.give(f(FirstBytes(s, r.text))) }
}

// valueFunc is f, which bounds what it reads by itself.
func (r *renderBounds) valueFunc(f func(interface{}) string) func(interface{}) (string, error) {
	return func(v interface{}) (string, error) {
		r.spend(reads(v))
		text := f(v)
		return text, r.take(len(text))
	}
}

func (r *renderBounds) functions() template.FuncMap {
	return template.FuncMap{
		"upper":       r.textFunc(strings.ToUpper),
		"lower":       r.textFunc(strings.ToLower),
		"title":       r.textFunc(cases.Title(language.English).String),
		"urlquery":    r.urlquery,
		"replace":     r.replace,
		"replaceAll":  r.replace,
		"split":       r.split,
		"join":        r.join,
		"stringSlice": r.stringSlice,
		stepName:      func() (string, error) { return "", r.step() },
		layoutName:    r.layout,
		"contains": func(s, part string) bool {
			r.spend(reads(s))
			return strings.Contains(s, part)
		},
		"eq": func(a, b interface{}) bool {
			r.spend(reads(a, b))
			return reflect.DeepEqual(a, b)
		},
		"ne": func(a, b interface{}) bool {
			r.spend(reads(a, b))
			return !reflect.DeepEqual(a, b)
		},
		// These read fields of any type; see alert_shape.go.
		"fields": func(v interface{}) map[string]interface{} {
			if _, ok := v.(map[string]interface{}); !ok {
				r.spend(reads(v))
			}
			return Fields(v)
		},
		"listOf": func(v interface{}) []interface{} {
			if _, ok := v.([]interface{}); !ok {
				r.spend(reads(v))
			}
			return ListOf(v)
		},
		"alertEntries": func(v interface{}) []interface{} {
			r.spend(2 * reads(v))
			return AlertEntries(v)
		},
		"entriesLeftOut": func(v interface{}) int {
			r.spend(reads(v))
			return EntriesLeftOut(v)
		},
		"entriesNote": func(v interface{}) string {
			r.spend(2 * reads(v))
			return EntriesNote(v)
		},
		"describeAlert": func(v interface{}) AlertDescription {
			r.spend(4 * reads(v))
			return DescribeAlert(v)
		},
		"describeAlerts": func(v interface{}) []AlertDescription {
			described := DescribeAlerts(v)
			r.spend(4*reads(v) + 10_000*len(described))
			return described
		},
		"describeEach": func(v interface{}) []AlertDescription {
			described := DescribeEach(v)
			r.spend(8*reads(v) + 10_000*len(described))
			return described
		},
		"alertStatus": func(v interface{}) string {
			r.spend(4 * reads(v))
			return AlertStatus(v)
		},
		"append":   r.append,
		"toString": r.toString,
		"escapeHTML": func(v interface{}) (string, error) {
			return r.give(html.EscapeString(textOf(v, r.text)))
		},
		"escapeSlack": r.valueFunc(EscapeSlack),
		"escapeTeams": r.valueFunc(EscapeTeams),
		"escapeLark":  r.valueFunc(EscapeLark),
		"codeSpan":    r.valueFunc(CodeSpan),
		"codeBlock":   r.valueFunc(CodeBlock),
		"larkCode":    r.valueFunc(LarkCode),
		// Escapers and code forms of the AWS issue templates.
		"escapeSlackPlain":  r.valueFunc(func(v interface{}) string { return EscapeSlackPlain(templateText(v)) }),
		"escapeLarkPlain":   r.valueFunc(func(v interface{}) string { return EscapeLarkPlain(templateText(v)) }),
		"escapeMarkdown":    r.valueFunc(func(v interface{}) string { return EscapeMarkdown(templateText(v)) }),
		"escapeTelegram":    r.valueFunc(func(v interface{}) string { return EscapeTelegramHTML(templateText(v)) }),
		"slackCode":         r.valueFunc(func(v interface{}) string { return SlackCode(templateText(v)) }),
		"markdownCodeBlock": r.valueFunc(func(v interface{}) string { return MarkdownCodeBlock(templateText(v)) }),
		"telegramCode":      r.valueFunc(func(v interface{}) string { return TelegramCode(templateText(v)) }),
		"larkCodeBlock":     r.valueFunc(func(v interface{}) string { return LarkCodeBlock(templateText(v)) }),
		"linkURL":           r.valueFunc(LinkURL),
		"slackURL":          r.valueFunc(SlackURL),
		"markdownURL":       r.valueFunc(MarkdownURL),
		"twoDecimals":       r.valueFunc(TwoDecimals),
		"verdictLabel":      r.valueFunc(VerdictLabel),
		"regexMatch":        r.regexMatch,
		"printf":            r.printf,
		"print":             r.ofArguments(func(args ...interface{}) string { return fmt.Sprint(args...) }),
		"println":           r.ofArguments(func(args ...interface{}) string { return fmt.Sprintln(args...) }),
		"html":              r.ofArguments(template.HTMLEscaper),
		// A character is written as up to six.
		"js": func(args ...interface{}) (string, error) {
			return r.give(template.JSEscaper(shortArguments(args, r.text/6)...))
		},
	}
}

func (r *renderBounds) toString(v interface{}) (string, error) {
	if s, ok := v.(string); ok {
		return s, nil // nothing is copied
	}
	return r.give(textOf(v, r.text))
}

func (r *renderBounds) urlquery(s string) (string, error) {
	// A byte is written as up to three.
	return r.give(url.QueryEscape(FirstBytes(s, r.text/3)))
}

func (r *renderBounds) split(s, sep string) ([]string, error) {
	r.spend(reads(s))
	parts := strings.SplitN(s, sep, r.parts)
	return parts, r.take(len(parts) * 16)
}

func (r *renderBounds) replace(s, old, new string) (string, error) {
	s, new = FirstBytes(s, r.text), FirstBytes(new, r.text)
	r.spend(reads(s))
	n := strings.Count(s, old)
	if growth := len(new) - len(old); growth > 0 {
		// So many already fill the text that is given.
		n = min(n, r.text/growth+1)
	}
	return r.give(strings.Replace(s, old, new, n))
}

func (r *renderBounds) join(parts []string, sep string) (string, error) {
	var b strings.Builder
	sep = FirstBytes(sep, r.text)
	for i, part := range parts {
		if i > 0 {
			b.WriteString(sep)
		}
		if b.WriteString(FirstBytes(part, r.text)); b.Len() > r.text {
			break
		}
	}
	return r.give(b.String())
}

// stringSlice has the first entries of a list as text.
func (r *renderBounds) stringSlice(items []interface{}) ([]string, error) {
	result, left := make([]string, 0, min(len(items), r.parts)), r.text
	for _, item := range items {
		if len(result) == r.parts || left <= 0 {
			break
		}
		text := textOf(item, left)
		result, left = append(result, text), left-len(text)
	}
	return result, r.take(len(result)*16 + r.text - left)
}

func (r *renderBounds) append(list []interface{}, items ...interface{}) ([]interface{}, error) {
	r.spend(16 * min(len(list), maxAppendedParts))
	list = append(list[:min(len(list), maxAppendedParts):min(cap(list), maxAppendedParts)], items...)
	return list, r.take(len(items) * 16)
}

func (r *renderBounds) regexMatch(expression, s string) (bool, error) {
	re, known := r.patterns[expression]
	if !known {
		if len(expression) > maxPatternBytes {
			return false, nil
		}
		// A few characters can stand for a very large expression, so its size is
		// known, and paid for, before it is made.
		if parsed, err := syntax.Parse(expression, syntax.Perl); err == nil {
			re.size = patternSize(parsed)
			r.spend(500 * re.size)
			if err := r.take(maxPatternBytes); err != nil {
				return false, err
			}
			re.Regexp, _ = regexp.Compile(expression)
		} else if err := r.take(maxPatternBytes); err != nil {
			return false, err
		}
		if len(r.patterns) < maxPatterns {
			r.patterns[expression] = re
		}
	}
	if re.Regexp == nil {
		return false, nil
	}
	// All of an expression can be open at each character.
	s = FirstBytes(s, maxMatchText)
	r.spend(len(s) * (16 + 8*re.size))
	if err := r.step(); err != nil {
		return false, err
	}
	return re.MatchString(s), nil
}

// patternSize is about the number of steps of a compiled expression.
func patternSize(re *syntax.Regexp) int {
	const most = maxRenderWork
	size := 1
	if re.Op == syntax.OpLiteral {
		size = len(re.Rune)
	}
	for _, sub := range re.Sub {
		size = min(size+patternSize(sub), most)
	}
	if re.Op == syntax.OpRepeat {
		size = min(size, most/1000) * max(re.Min+1, re.Max, 1) // the parser allows up to 1000
	}
	return size
}

// ofArguments is f for arguments whose text has a bounded length together.
func (r *renderBounds) ofArguments(f func(...interface{}) string) func(...interface{}) (string, error) {
	return func(args ...interface{}) (string, error) { return r.give(f(shortArguments(args, r.text)...)) }
}

// shortArguments is args with only as much of their text as the first limit
// bytes of a result can hold. Numbers stay numbers, and a missing field is an
// empty text.
func shortArguments(args []interface{}, limit int) []interface{} {
	var short []interface{}
	left := limit
	for i, arg := range args {
		switch arg.(type) {
		case bool, int, int64, float64:
			continue
		case nil:
			if short == nil {
				short = slices.Clone(args)
			}
			short[i] = ""
			continue
		}
		text := textOf(arg, left+utf8.UTFMax) // over left when there is more
		if len(text) <= left {
			left -= len(text)
			continue
		}
		if short == nil {
			short = slices.Clone(args)
		}
		short[i], left = FirstBytes(text, left), 0
	}
	if short == nil {
		return args
	}
	return short
}

// printf is fmt.Sprintf with bounds on the format, the arguments and the width
// a verb pads to.
func (r *renderBounds) printf(format string, args ...interface{}) (string, error) {
	format = FirstBytes(format, r.text)
	verbs, padding, stars, again := 1, 0, 0, false
	for i := strings.IndexByte(format, '%'); i >= 0 && i < len(format); {
		// A verb is a percent sign, its flags and numbers, and a letter or, for
		// the sign itself, a second one.
		end := i + 1
		for end < len(format) && strings.IndexByte("-+# 0123456789.*[]", format[end]) >= 0 {
			end++
		}
		verb := format[i:end]
		next := strings.IndexByte(format[min(end+1, len(format)):], '%')
		if i = end + 1 + next; next < 0 {
			i = len(format)
		}
		verbs++
		again = again || strings.Contains(verb, "[")
		stars += strings.Count(verb, "*")
		for _, digits := range strings.FieldsFunc(verb, func(c rune) bool { return c < '0' || c > '9' }) {
			n, err := strconv.Atoi(digits)
			if err != nil {
				n = r.text
			}
			padding += min(n, r.text)
		}
	}
	for _, arg := range args {
		if n := reflect.ValueOf(arg); stars > 0 && n.CanInt() {
			padding += stars * int(min(max(n.Int(), -n.Int(), 0), int64(r.text)))
		}
	}
	if padding >= r.text {
		return r.give(format) // no message is so wide
	}
	limit := r.text
	if again {
		limit /= verbs // each verb may show all arguments
	}
	return r.give(fmt.Sprintf(format, shortArguments(args, limit)...))
}

// textOf is the first limit bytes of v as fmt.Sprint writes it, and empty for a
// missing field. Only so much is built of an alert's wide lists and objects.
func textOf(v interface{}, limit int) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return FirstBytes(s, limit)
	}
	w := valueWriter{limit: limit}
	w.write(v)
	return FirstBytes(w.String(), limit)
}

type valueWriter struct {
	strings.Builder
	limit int
}

func (w *valueWriter) full() bool { return w.Len() > w.limit }

func (w *valueWriter) write(v interface{}) {
	switch v := v.(type) {
	case nil:
		w.WriteString("<nil>")
	case string:
		// One byte more than fits, so that full sees it.
		w.WriteString(v[:min(len(v), max(w.limit-w.Len(), 0)+utf8.UTFMax)])
	case bool:
		w.WriteString(strconv.FormatBool(v))
	case []interface{}:
		w.WriteByte('[')
		for i, item := range v {
			if w.full() {
				return
			}
			if i > 0 {
				w.WriteByte(' ')
			}
			w.write(item)
		}
		w.WriteByte(']')
	case map[string]interface{}:
		w.writeFields(v)
	case TemplateDict:
		w.writeFields(v)
	default:
		w.WriteString(fmt.Sprint(v))
	}
}

func (w *valueWriter) writeFields(fields map[string]interface{}) {
	w.WriteString("map[")
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	for i, name := range names {
		if w.full() {
			return
		}
		if i > 0 {
			w.WriteByte(' ')
		}
		w.write(name)
		w.WriteByte(':')
		w.write(fields[name])
	}
	w.WriteByte(']')
}
