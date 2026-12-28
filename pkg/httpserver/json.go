package httpserver

import "errors"

var (
	errTooDeep       = errors.New("the JSON is nested too deeply")
	errTooManyValues = errors.New("the JSON has too many values")
	errTooManyAlerts = errors.New("too many alerts in one request")
)

// jsonLimits bounds what a JSON body may make the decoder build. items is the
// length of a top-level array, zero for no limit of its own.
type jsonLimits struct {
	depth, values, items int
}

type jsonShape struct {
	values int
	// array is set when the body is a top-level array of items entries.
	array bool
	items int
}

// scanJSON counts values, nesting and top-level array entries in one pass over
// the bytes, building nothing. It does not check the syntax: the decoder
// refuses invalid JSON before it builds anything, and for valid JSON the
// counts are exact. Object keys are not values.
func scanJSON(body []byte, limits jsonLimits) (jsonShape, error) {
	var shape jsonShape
	depth, tokens := 0, 0
	inScalar := false
	for i := 0; i < len(body); i++ {
		switch char := body[i]; char {
		case ' ', '\t', '\r', '\n':
			inScalar = false
			continue
		case ',':
			inScalar = false
			if depth == 1 && shape.array {
				shape.items++
			}
		case ':':
			// What came before was a key.
			inScalar = false
			tokens--
		case '}', ']':
			inScalar = false
			depth--
		case '{', '[':
			inScalar = false
			if tokens == 0 && depth == 0 && char == '[' {
				shape.array = true
			}
			tokens++
			if depth++; depth > limits.depth {
				return shape, errTooDeep
			}
		case '"':
			inScalar = false
			tokens++
			i = endOfString(body, i+1)
		default:
			if !inScalar {
				inScalar = true
				tokens++
			}
		}
		// A key is counted until its colon, hence the one extra.
		if tokens > limits.values+1 {
			return shape, errTooManyValues
		}
		if limits.items > 0 && shape.items >= limits.items {
			return shape, errTooManyAlerts
		}
	}
	shape.values = tokens
	if shape.values > limits.values {
		return shape, errTooManyValues
	}
	// Entries are one more than the commas between them, except in [].
	if shape.array && shape.values > 1 {
		shape.items++
	}
	return shape, nil
}

// endOfString returns the index of the quote that ends the string starting at
// from, or the end of the body.
func endOfString(body []byte, from int) int {
	for ; from < len(body); from++ {
		switch body[from] {
		case '"':
			return from
		case '\\':
			from++
		}
	}
	return from
}
