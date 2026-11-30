package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hiono/taxion/internal/provider"
)

func TestPlannerFormReviewAndActions(t *testing.T) {
	request := provider.FormRequest{
		Message:         "Choose an option",
		RequestedSchema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string","oneOf":[{"const":"a","title":"A"},{"const":"b","title":"B"}]}},"required":["answer"]}`),
	}
	for _, test := range []struct {
		name, input, action, answer string
	}{
		{"review and edit", "1\n:edit\n2\nyes\n", "accept", "b"},
		{"decline", ":decline\n", "decline", ""},
		{"cancel", ":cancel\n", "cancel", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			var records []string
			input := formTestInput(t, test.input)
			response, err := askPlannerForm(context.Background(), bufio.NewReader(input), input, &output, request,
				func(label, body string) error { records = append(records, label+"\n"+body); return nil })
			if err != nil {
				t.Fatal(err)
			}
			if response.Action != test.action || len(records) != 2 || !strings.Contains(records[0], request.Message) {
				t.Fatalf("response=%#v records=%q", response, records)
			}
			if test.action == "accept" && response.Content["answer"] != test.answer {
				t.Fatalf("content=%#v", response.Content)
			}
			if test.action != "accept" && response.Content != nil {
				t.Fatalf("unexpected content=%#v", response.Content)
			}
			if !strings.Contains(output.String(), "Planner asks: Choose an option") {
				t.Fatalf("form not shown: %q", output.String())
			}
		})
	}
}

func TestPlannerFormPreservesTextWhitespace(t *testing.T) {
	request := provider.FormRequest{Message: "Answer", RequestedSchema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`)}
	input := formTestInput(t, "  original text  \nyes\n")
	response, err := askPlannerForm(context.Background(), bufio.NewReader(input), input, &bytes.Buffer{}, request, func(string, string) error { return nil })
	if err != nil || response.Content["answer"] != "  original text  " {
		t.Fatalf("response=%#v err=%v", response, err)
	}
}

func TestPlannerFormRejectsInvalidSchemaWithoutAsking(t *testing.T) {
	for _, schema := range []string{
		`null`,
		`{"type":"object","properties":{"answer":{"type":"string","pattern":"^[0-9]{4}$"}}}`,
		`{"type":"object","properties":{"answer":{"type":"array","items":{"type":"string","enum":["a"],"pattern":"a"}}}}`,
	} {
		t.Run(schema, func(t *testing.T) {
			input := formTestInput(t, "unused\n")
			_, err := askPlannerForm(context.Background(), bufio.NewReader(input), input, &bytes.Buffer{},
				provider.FormRequest{Message: "Question", RequestedSchema: json.RawMessage(schema)},
				func(string, string) error { t.Fatal("invalid form was recorded"); return nil })
			if !errors.Is(err, provider.ErrACPInvalidForm) {
				t.Fatalf("invalid schema error = %v", err)
			}
		})
	}
}

func TestPlannerFormValidatesMultiselect(t *testing.T) {
	request := provider.FormRequest{Message: "Choose", RequestedSchema: json.RawMessage(
		`{"type":"object","properties":{"items":{"type":"array","minItems":1,"items":{"anyOf":[{"const":"x","title":"X"},{"const":"y","title":"Y"}]}}},"required":["items"]}`)}
	var output bytes.Buffer
	input := formTestInput(t, "3\n1,2\nyes\n")
	response, err := askPlannerForm(context.Background(), bufio.NewReader(input), input, &output, request, func(string, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	values, ok := response.Content["items"].([]string)
	if !ok || strings.Join(values, ",") != "x,y" || !strings.Contains(output.String(), "Invalid answer") {
		t.Fatalf("response=%#v output=%q", response, output.String())
	}
}

func TestPlannerFormValidatesChoiceConstraints(t *testing.T) {
	request := provider.FormRequest{Message: "Choose", RequestedSchema: json.RawMessage(
		`{"type":"object","properties":{"answer":{"type":"string","enum":["x","valid"],"minLength":3}},"required":["answer"]}`)}
	var output bytes.Buffer
	input := formTestInput(t, "1\n2\nyes\n")
	response, err := askPlannerForm(context.Background(), bufio.NewReader(input), input, &output, request, func(string, string) error { return nil })
	if err != nil || response.Content["answer"] != "valid" || !strings.Contains(output.String(), "Invalid answer") {
		t.Fatalf("response=%#v output=%q err=%v", response, output.String(), err)
	}
}

func TestPlannerFormInputCancellationDoesNotConsumeLaterInput(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("native forms are supported on Linux or Windows")
	}
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	reader := bufio.NewReader(input)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := readPlannerFormLine(ctx, reader, input); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled read = %v", err)
	}
	if _, err := writer.WriteString("later answer\n"); err != nil {
		t.Fatal(err)
	}
	if got, err := readPlannerFormLine(context.Background(), reader, input); err != nil || got != "later answer\n" {
		t.Fatalf("later read = %q, %v", got, err)
	}
}

func TestPlannerFormWaitsForAnswerAfterQuestion(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("native forms are supported on Linux or Windows")
	}
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	question := make(chan string, 1)
	result := make(chan provider.FormResponse, 1)
	errors := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		response, err := askPlannerForm(ctx, bufio.NewReader(input), input, &bytes.Buffer{},
			provider.FormRequest{Message: "Which?", RequestedSchema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)},
			func(label, body string) error {
				if label == "Planner form question:" {
					question <- body
				}
				return nil
			})
		result <- response
		errors <- err
	}()
	select {
	case body := <-question:
		if !strings.Contains(body, "Which?") || !strings.Contains(body, `"answer"`) {
			t.Fatalf("question = %q", body)
		}
	case <-ctx.Done():
		t.Fatal("question was not delivered")
	}
	if _, err := writer.WriteString("chosen\nyes\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-result:
		if err := <-errors; err != nil || response.Action != "accept" || response.Content["answer"] != "chosen" {
			t.Fatalf("response=%#v err=%v", response, err)
		}
	case <-ctx.Done():
		t.Fatal("form did not resume")
	}
}

func formTestInput(t *testing.T, text string) *os.File {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "form-input")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	return file
}
