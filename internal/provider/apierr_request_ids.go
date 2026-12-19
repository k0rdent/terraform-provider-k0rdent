package provider

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func waitErrorDetail(err error) string {
	if capacity, ok := errors.AsType[capacityWaitError](err); ok {
		return err.Error() + "\n\n" + capacity.advice + diagnosticRequestIDs(capacity.attempt, oneLine(capacity.requestID))
	}
	return err.Error() + errorRequestIDs(err)
}

func errorRequestIDs(err error) string {
	if answer, ok := errors.AsType[*answerError](err); ok {
		return diagnosticRequestIDs(answer.attempt, answer.requestID)
	}
	return diagnosticRequestIDs(k0rdent.RequestFailureIDs(err))
}

func diagnosticRequestIDs(attempt k0rdent.RequestAttempt, id string) string {
	if attempt.ID == "" {
		return requestIDLine(id)
	}
	if id == "" {
		id = "unavailable"
	}
	return fmt.Sprintf("\n\nOperation id: %s (attempt %d)", attempt.ID, attempt.Number) + requestIDLine(id)
}

func withoutInlineRequestID(err error) string {
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	return strings.Replace(err.Error(), apiErr.Error(), apiErr.ErrorWithoutRequestID(), 1)
}

func requestIDLine(id string) string {
	if id == "" {
		return ""
	}
	return "\n\nRequest id: " + id
}

func oneLine(text string) string {
	escaped := func(r rune) bool { return unicode.IsControl(r) || isEscapedControl(r) }
	if strings.IndexFunc(text, escaped) < 0 {
		return text
	}
	var b strings.Builder
	for _, r := range text {
		if escaped(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
