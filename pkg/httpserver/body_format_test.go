package httpserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

// built is what the parsers a handler may call made of a request.
type built struct {
	Name          string // what BodyParser found
	Fields, Parts int
}

func parsesEverything() *fiber.App {
	app := New(Options{SignedIn: func(*fiber.Ctx) bool { return true }})
	app.All("/*", func(c *fiber.Ctx) error {
		var body struct {
			Name string `json:"name" form:"name" xml:"name"`
		}
		_ = c.BodyParser(&body)
		_ = c.FormValue("none")
		got := built{Name: body.Name, Fields: c.Context().PostArgs().Len()}
		if form, err := c.MultipartForm(); err == nil {
			got.Parts = len(form.Value) + len(form.File)
		}
		return c.JSON(got)
	})
	return app
}

const (
	alertRoute  = "/api/incidents"
	signInRoute = "/api/auth/gateway-session"
	adminRoute  = "/api/admin/teams"
	uploadRoute = "/api/agent/runbooks"
)

var (
	formTypes = []string{
		"application/x-www-form-urlencoded", "Application/X-WWW-Form-URLencoded; charset=utf-8", "application/x-www-form-urlencoded ;a=b",
		"application/x-www-form-urlencodedx", "application/vnd.x+x-www-form-urlencoded", "application/x-www-form-urlencoded+json", "application/x-www-form-urlencoded, application/json",
	}
	otherTypes = []string{"", "text/plain", "application/octet-stream", "nonsense", "application/json", "application/vnd.x+json; charset=utf-8", "text/xml", "Application/XML", "application/x+xml", "multipart/form-data; boundary=b", "Multipart/Form-Data; boundary=b", "multipart/x+form-data; boundary=b"}
)

// Whatever a request calls itself and however it begins, no parser builds more
// from it than was counted.
func TestNoParserBuildsMoreThanWasCounted(t *testing.T) {
	app := parsesEverything()
	many := strings.Repeat("a&", maxFormFields)
	for _, route := range []string{alertRoute, signInRoute, adminRoute, uploadRoute} {
		for _, contentType := range append(formTypes, otherTypes...) {
			for _, body := range []string{many, `{"a":"` + many + `"}`, `[["` + many + `"]]`, " \r\n\t{" + many, "\v[" + many, "<a>" + many + "</a>", manyParts(200)} {
				resp, answer := post(t, app, route, []byte(body), "Content-Type", contentType)
				if resp.StatusCode != fiber.StatusOK {
					continue
				}
				var got built
				if err := json.Unmarshal([]byte(answer), &got); err != nil {
					t.Fatal(err)
				}
				if got.Fields > 1 || got.Parts > 0 && route != uploadRoute {
					t.Errorf("%s, type %q, body %.12q: %+v", route, contentType, body, got)
				}
			}
		}
	}
}

// Each route still takes what its senders send.
func TestBodiesAreParsedByTheirType(t *testing.T) {
	app := parsesEverything()
	fields := func(count int) string { return "name=x" + strings.Repeat("&a", count-1) }
	files := "--b\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\nx\r\n--b--\r\n"
	for _, c := range []struct {
		route, contentType, body string
		status                   int
		want                     built
	}{
		{alertRoute, "application/json", `{"name":"x&y"}`, 200, built{Name: "x&y"}},
		{alertRoute, "application/vnd.x+json; charset=utf-8", ` {"name":"x"}`, 200, built{Name: "x"}},
		{alertRoute, formTypes[0], fields(3), 200, built{}},
		{alertRoute, "multipart/form-data; boundary=b", files, 200, built{}},
		{signInRoute, formTypes[0], fields(100), 200, built{Name: "x", Fields: 100}},
		{signInRoute, formTypes[1], fields(101), 400, built{}},
		{adminRoute, formTypes[1], fields(maxFormFields), 200, built{Name: "x", Fields: maxFormFields}},
		{adminRoute, formTypes[0], fields(maxFormFields + 1), 400, built{}},
		{adminRoute, "multipart/form-data; boundary=b", files, 200, built{}},
		{uploadRoute, "multipart/form-data; boundary=b", files, 200, built{Name: "x", Parts: 1}},
		{adminRoute, "application/xml", "<a><name>x</name></a>", 200, built{}},
		{adminRoute, "application/vnd.x+xml", "<a><name>x</name></a>", 200, built{}},
	} {
		resp, answer := post(t, app, c.route, []byte(c.body), "Content-Type", c.contentType)
		var got built
		if resp.StatusCode == 200 {
			if err := json.Unmarshal([]byte(answer), &got); err != nil {
				t.Fatal(err)
			}
		}
		if resp.StatusCode != c.status || got != c.want {
			t.Errorf("%s, type %q, body %.20q: %d %+v, want %d %+v", c.route, c.contentType, c.body, resp.StatusCode, got, c.status, c.want)
		}
	}
	// JSON that does not call itself so is not taken for it: another site can
	// make a browser send that.
	for _, contentType := range append(formTypes[:5:5], "", "text/plain", "multipart/form-data; boundary=b") {
		if _, answer := post(t, app, adminRoute, []byte(`{"name":"x"}`), "Content-Type", contentType); !strings.Contains(answer, `"Name":""`) {
			t.Errorf("type %q: %s", contentType, answer)
		}
	}
}

// Of two types only one counts, and it is the one that is parsed.
func TestTwoContentTypes(t *testing.T) {
	address := serve(t, parsesEverything(), 20, 10)
	body := `{"a":"` + strings.Repeat("a&", maxFormFields) + `"}`
	for _, types := range [][2]string{{"application/json", formTypes[0]}, {formTypes[0], "application/json"}, {"multipart/form-data; boundary=b", formTypes[0]}} {
		c := dial(t, address).send("POST %s HTTP/1.1\r\n%sContent-Type: %s\r\ncontent-type: %s\r\nContent-Length: %d\r\n\r\n%s", alertRoute, host, types[0], types[1], len(body), body)
		if status, _, answer := c.answer(); status != 200 || !strings.Contains(answer, fmt.Sprintf(`"Fields":%d`, 0)) {
			t.Errorf("%q: %d %s", types, status, answer)
		}
	}
}
