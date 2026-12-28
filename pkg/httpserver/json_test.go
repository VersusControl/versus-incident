package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

func countValues(value any) int {
	total := 1
	switch value := value.(type) {
	case []any:
		for _, entry := range value {
			total += countValues(entry)
		}
	case map[string]any:
		for _, entry := range value {
			total += countValues(entry)
		}
	}
	return total
}

func randomValue(random *rand.Rand, depth int) any {
	kind := random.IntN(7)
	if depth == 0 {
		kind = random.IntN(5)
	}
	texts := []string{"", `"`, `\`, `a\"b`, `{[,:]}`, "\n", "é世", `\\`}
	switch kind {
	case 0:
		return nil
	case 1:
		return random.IntN(2) == 0
	case 2:
		return random.Float64()*2000 - 1000
	case 3, 4:
		return texts[random.IntN(len(texts))]
	case 5:
		out := make([]any, random.IntN(5))
		for i := range out {
			out[i] = randomValue(random, depth-1)
		}
		return out
	default:
		out := map[string]any{}
		for i := range random.IntN(5) {
			out[fmt.Sprint(i, texts[random.IntN(len(texts))])] = randomValue(random, depth-1)
		}
		return out
	}
}

// The scan must see exactly what the decoder would build.
func TestScanCountsWhatTheDecoderBuilds(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 5000 {
		value := randomValue(random, 6)
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if random.IntN(2) == 0 {
			encoded, _ = json.MarshalIndent(value, "", " ")
		}
		values := countValues(value)
		items, isArray := value.([]any)
		shape, err := scanJSON(encoded, jsonLimits{depth: 7, values: values, items: len(items) + 1})
		if err != nil || shape.values != values || shape.array != isArray || shape.items != len(items) {
			t.Fatalf("%s: got %+v err %v, want %d values, array %t with %d items", encoded, shape, err, values, isArray, len(items))
		}
		if _, err := scanJSON(encoded, jsonLimits{depth: 7, values: values - 1}); !errors.Is(err, errTooManyValues) {
			t.Fatalf("%s: err %v with a limit one below its %d values", encoded, err, values)
		}
	}
}

func TestScanLimits(t *testing.T) {
	limits := jsonLimits{depth: 32, values: 100, items: 5}
	nested := func(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }
	for _, test := range []struct {
		name, body string
		want       error
	}{
		{"32 levels", nested(32), nil},
		{"33 levels", nested(33), errTooDeep},
		{"33 levels of objects", strings.Repeat(`{"a":`, 33) + "1" + strings.Repeat("}", 33), errTooDeep},
		{"unclosed levels", strings.Repeat("[", 33), errTooDeep},
		{"5 items", "[{},{},{},{},{}]", nil},
		{"6 items", " [{},{},{},{},{},{}]", errTooManyAlerts},
		{"6 items in an object", `{"alerts":[{},{},{},{},{},{}]}`, nil},
		{"brackets in a string", `{"a":"` + strings.Repeat("[", 200) + `"}`, nil},
		{"escaped quotes", `{"a":"` + strings.Repeat(`\"[,`, 200) + `"}`, nil},
		{"unfinished string", `{"a":"\`, nil},
		{"empty", "", nil},
	} {
		if _, err := scanJSON([]byte(test.body), limits); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", test.name, err, test.want)
		}
	}
}
