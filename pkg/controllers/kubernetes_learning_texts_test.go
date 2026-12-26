package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/VersusControl/versus-incident/pkg/kubernetes"

	"github.com/gofiber/fiber/v2"
)

// machineWord matches a snake_case word, a setting key such as logs.streams
// and a camelCase word.
var machineWord = regexp.MustCompile(`[A-Za-z0-9]_[A-Za-z0-9]|\b[a-z]+\.[a-z]+|\b[a-z]+[A-Z]\w*`)

// Every message the learning endpoints answer reads as a sentence for a
// person; the code beside it is what a script matches.
func TestLearningErrorsAreWrittenForAPerson(t *testing.T) {
	shared := []error{
		kubernetes.ErrInvalidArguments, kubernetes.ErrClusterNotFound, kubernetes.ErrLearningStorageUnavailable,
		context.DeadlineExceeded, errors.New("driver detail"),
	}
	messages := []string{rebuildNeedsEnterpriseReason}
	for _, err := range append(shared, kubernetes.ErrLearningInvalidCursor) {
		app := fiber.New()
		app.Get("/", func(ctx *fiber.Ctx) error { return writeLearningError(ctx, err) })
		response, testErr := app.Test(httptest.NewRequest("GET", "/", nil), -1)
		if testErr != nil {
			t.Fatal(testErr)
		}
		var value map[string]any
		decodeErr := json.NewDecoder(response.Body).Decode(&value)
		_ = response.Body.Close()
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		message, _ := value["error"].(string)
		if code, _ := value["code"].(string); code == "" || message == "" {
			t.Fatalf("%v answers %v, want a code and a message", err, value)
		}
		messages = append(messages, message)
	}
	for _, err := range append(shared, kubernetes.ErrRebuildNotFound, kubernetes.ErrRebuildRunning, kubernetes.ErrRebuildPreviewExpired,
		errRebuildInvalidBody, errRebuildLane, errRebuildWindowHalf, errRebuildWindowTime, errRebuildWindowUTC, errRebuildWindowOrder,
		errRebuildWindowAhead, errRebuildID, errRebuildCluster) {
		_, _, message := learningRebuildErrorClass(err)
		messages = append(messages, message)
	}
	for _, message := range messages {
		if message == "" || !unicode.IsUpper([]rune(message)[0]) || !strings.HasSuffix(message, ".") {
			t.Errorf("%q is not a sentence", message)
		}
		if word := machineWord.FindString(message); word != "" {
			t.Errorf("%q holds the code %q", message, word)
		}
		if strings.Contains(message, "driver detail") {
			t.Errorf("%q carries the error's own text", message)
		}
	}
}
