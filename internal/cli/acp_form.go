package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/mail"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hiono/taxion/internal/provider"
)

type formField struct {
	Type        string   `json:"type"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Enum        []string `json:"enum"`
	OneOf       []struct {
		Const string `json:"const"`
		Title string `json:"title"`
	} `json:"oneOf"`
	AnyOf []struct {
		Const string `json:"const"`
		Title string `json:"title"`
	} `json:"anyOf"`
	Items     *formField      `json:"items"`
	Format    string          `json:"format"`
	Pattern   json.RawMessage `json:"pattern"`
	MinLength *int            `json:"minLength"`
	MaxLength *int            `json:"maxLength"`
	MinItems  *int            `json:"minItems"`
	MaxItems  *int            `json:"maxItems"`
	Minimum   *float64        `json:"minimum"`
	Maximum   *float64        `json:"maximum"`
}

func askPlannerForm(ctx context.Context, input *bufio.Reader, file *os.File, output io.Writer, request provider.FormRequest, record func(string, string) error) (provider.FormResponse, error) {
	var schema struct {
		Type       string               `json:"type"`
		Properties map[string]formField `json:"properties"`
		Required   []string             `json:"required"`
	}
	if err := json.Unmarshal(request.RequestedSchema, &schema); err != nil || schema.Type != "object" || schema.Properties == nil {
		return provider.FormResponse{}, fmt.Errorf("%w: expected an object", provider.ErrACPInvalidForm)
	}
	keys := make([]string, 0, len(schema.Properties))
	required := make(map[string]bool)
	for _, key := range schema.Required {
		if _, ok := schema.Properties[key]; !ok {
			return provider.FormResponse{}, fmt.Errorf("%w: required field is unknown", provider.ErrACPInvalidForm)
		}
		required[key] = true
	}
	for key, field := range schema.Properties {
		if key == "" || !field.supported() {
			return provider.FormResponse{}, fmt.Errorf("%w: unsupported field", provider.ErrACPInvalidForm)
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if err := record("Planner form question:", request.Message+"\n"+string(request.RequestedSchema)); err != nil {
		return provider.FormResponse{}, err
	}
	if _, err := fmt.Fprintf(output, "Planner asks: %s\nDo not enter passwords, credentials, or other secrets. Use :decline or :cancel at any prompt.\n", request.Message); err != nil {
		return provider.FormResponse{}, err
	}
	read := func(prompt string) (string, error) {
		if _, err := fmt.Fprint(output, prompt); err != nil {
			return "", err
		}
		line, err := readPlannerFormLine(ctx, input, file)
		if err != nil && (err != io.EOF || line == "") {
			return "", fmt.Errorf("read form answer: %w", err)
		}
		return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
	}
	response := provider.FormResponse{Action: "accept", Content: map[string]any{}}
	for {
		for _, key := range keys {
			field := schema.Properties[key]
			var display strings.Builder
			fmt.Fprintf(&display, "\n%s (%s)", key, field.Type)
			if field.Title != "" {
				fmt.Fprintf(&display, " - %s", field.Title)
			}
			if field.Description != "" {
				fmt.Fprintf(&display, "\n%s", field.Description)
			}
			for i, choice := range field.choiceLabels() {
				fmt.Fprintf(&display, "\n%d. %s", i+1, choice)
			}
			if field.Type == "array" {
				fmt.Fprint(&display, "\nEnter comma-separated choice numbers.")
			} else if len(field.choices()) > 0 {
				fmt.Fprint(&display, "\nEnter a choice number or value.")
			}
			if !required[key] {
				fmt.Fprint(&display, "\nOptional: leave blank to omit.")
			}
			if _, err := fmt.Fprint(output, display.String()); err != nil {
				return provider.FormResponse{}, err
			}
			for {
				answer, err := read("\nAnswer the planner's question (one line): ")
				if err != nil {
					return provider.FormResponse{}, err
				}
				if answer == ":decline" || answer == ":cancel" {
					response = provider.FormResponse{Action: strings.TrimPrefix(answer, ":")}
					break
				}
				if answer == "" && !required[key] {
					delete(response.Content, key)
					break
				}
				value, ok := field.parse(answer)
				if !ok {
					fmt.Fprintln(output, "Invalid answer; try again.")
					continue
				}
				response.Content[key] = value
				break
			}
			if response.Action != "accept" {
				break
			}
		}
		if response.Action != "accept" {
			break
		}
		preview, err := json.Marshal(response.Content)
		if err != nil {
			return provider.FormResponse{}, err
		}
		edit := false
		for {
			choice, err := read("\nReview answers: " + string(preview) + "\nSend? [yes/:edit/:decline/:cancel]: ")
			if err != nil {
				return provider.FormResponse{}, err
			}
			switch strings.TrimSpace(choice) {
			case "yes":
			case ":edit":
				edit = true
			case ":decline", ":cancel":
				response = provider.FormResponse{Action: strings.TrimPrefix(strings.TrimSpace(choice), ":")}
			default:
				fmt.Fprintln(output, "Please choose yes, :edit, :decline, or :cancel.")
				continue
			}
			break
		}
		if edit {
			continue
		}
		break
	}
	savedResponse := map[string]any{"action": response.Action}
	if response.Action == "accept" {
		savedResponse["content"] = response.Content
	}
	saved, err := json.Marshal(savedResponse)
	if err != nil {
		return provider.FormResponse{}, err
	}
	if err := record("Planner form answer:", string(saved)); err != nil {
		return provider.FormResponse{}, err
	}
	return response, nil
}

func (f formField) supported() bool {
	if len(f.Pattern) > 0 {
		return false
	}
	switch f.Type {
	case "string":
		return f.Items == nil && (f.Format == "" || f.Format == "email" || f.Format == "uri" || f.Format == "date" || f.Format == "date-time")
	case "boolean", "integer", "number":
		return f.Items == nil
	case "array":
		return f.Items != nil && (f.Items.Type == "string" || f.Items.Type == "" && len(f.Items.AnyOf) > 0) && len(f.Items.choices()) > 0 && f.Items.Items == nil && len(f.Items.Pattern) == 0
	default:
		return false
	}
}

func (f formField) choices() []string {
	if f.Type == "array" && f.Items != nil {
		return f.Items.choices()
	}
	choices := append([]string(nil), f.Enum...)
	for _, option := range f.OneOf {
		choices = append(choices, option.Const)
	}
	for _, option := range f.AnyOf {
		choices = append(choices, option.Const)
	}
	return choices
}

func (f formField) choiceLabels() []string {
	if f.Type == "array" && f.Items != nil {
		return f.Items.choiceLabels()
	}
	labels := append([]string(nil), f.Enum...)
	for _, option := range f.OneOf {
		labels = append(labels, option.Title+" ("+option.Const+")")
	}
	for _, option := range f.AnyOf {
		labels = append(labels, option.Title+" ("+option.Const+")")
	}
	return labels
}

func (f formField) parse(answer string) (any, bool) {
	switch f.Type {
	case "string":
		if choices := f.choices(); len(choices) > 0 {
			if index, err := strconv.Atoi(answer); err == nil && index > 0 && index <= len(choices) {
				answer = choices[index-1]
			}
			found := false
			for _, choice := range choices {
				if answer == choice {
					found = true
					break
				}
			}
			if !found {
				return nil, false
			}
		}
		length := utf8.RuneCountInString(answer)
		if f.MinLength != nil && length < *f.MinLength || f.MaxLength != nil && length > *f.MaxLength {
			return nil, false
		}
		switch f.Format {
		case "":
		case "email":
			parsed, err := mail.ParseAddress(answer)
			if err != nil || parsed.Address != answer {
				return nil, false
			}
		case "uri":
			parsed, err := url.ParseRequestURI(answer)
			if err != nil || !parsed.IsAbs() {
				return nil, false
			}
		case "date":
			if _, err := time.Parse("2006-01-02", answer); err != nil {
				return nil, false
			}
		case "date-time":
			if _, err := time.Parse(time.RFC3339, answer); err != nil {
				return nil, false
			}
		default:
			return nil, false
		}
		return answer, true
	case "boolean":
		value, err := strconv.ParseBool(strings.TrimSpace(answer))
		return value, err == nil
	case "integer":
		value, err := strconv.ParseInt(strings.TrimSpace(answer), 10, 64)
		return value, err == nil && f.inRange(float64(value))
	case "number":
		value, err := strconv.ParseFloat(strings.TrimSpace(answer), 64)
		return value, err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) && f.inRange(value)
	case "array":
		if answer == "" {
			if f.MinItems == nil || *f.MinItems == 0 {
				return []string{}, true
			}
			return nil, false
		}
		values := strings.Split(answer, ",")
		if f.MinItems != nil && len(values) < *f.MinItems || f.MaxItems != nil && len(values) > *f.MaxItems {
			return nil, false
		}
		seen := map[string]bool{}
		for i, value := range values {
			value = strings.TrimSpace(value)
			item := *f.Items
			item.Type = "string"
			parsed, ok := item.parse(value)
			if !ok || value == "" || seen[parsed.(string)] {
				return nil, false
			}
			values[i] = parsed.(string)
			seen[values[i]] = true
		}
		return values, true
	}
	return nil, false
}

func (f formField) inRange(value float64) bool {
	return (f.Minimum == nil || value >= *f.Minimum) && (f.Maximum == nil || value <= *f.Maximum)
}
