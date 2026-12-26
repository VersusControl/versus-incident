package httpserver

import (
	"bytes"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/utils"
	"github.com/valyala/fasthttp"
)

// otherBody is a content type that no parser of a request takes.
const otherBody = fiber.MIMETextPlain

// checkBody is the one place that decides how a body will be parsed. It counts
// what that builds, and sets the content type so that every parser a handler
// may call agrees:
//
//   - a body that starts like JSON is JSON, whatever its type says, because some
//     handlers decode it without looking at that. A type for something else is
//     dropped. It does not become a JSON type: a page of another site can send
//     any other type without asking, so a handler must not take it for JSON.
//   - a form may have few fields, and none on the alert route, where a form is no
//     alert.
//   - an upload of files is only one on a route for uploads.
//   - nothing takes XML.
func checkBody(header *fasthttp.RequestHeader, body []byte, limit limit) (jsonShape, error) {
	form, foreign := parsersOf(string(header.ContentType()))
	if start := bytes.TrimLeft(body, " \t\r\n"); len(start) > 0 && (start[0] == '{' || start[0] == '[') {
		if form || foreign {
			header.SetContentType(otherBody)
		}
		return scanJSON(body, limit.json)
	}
	switch {
	case form && limit.kind != AlertIntake:
		header.SetContentType(fiber.MIMEApplicationForm)
		if bytes.Count(body, []byte("&")) >= min(maxFormFields, limit.json.values) {
			return jsonShape{}, errFormFields
		}
	case form || foreign && limit.kind != Upload:
		header.SetContentType(otherBody)
	}
	return jsonShape{}, nil
}

// parsersOf reports whether a parser takes the content type for a form, or for
// something else that is not JSON. Fiber and fasthttp read it in their own ways:
// Fiber takes "application/x+json" for JSON, and fasthttp whatever begins like a
// form for one.
func parsersOf(contentType string) (form, foreign bool) {
	whole := strings.ToLower(strings.TrimSpace(contentType))
	short, _, _ := strings.Cut(utils.ParseVendorSpecificContentType(whole), ";")
	is := func(mime string) bool { return strings.HasPrefix(whole, mime) || strings.HasPrefix(short, mime) }
	return is(fiber.MIMEApplicationForm), is(fiber.MIMEMultipartForm) || is(fiber.MIMETextXML) || is(fiber.MIMEApplicationXML)
}
