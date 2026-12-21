package transcribe

import (
	"errors"
	"fmt"
)

type HTTPStatusError struct {
	Provider   string
	Speaker    string
	StatusCode int
	Body       string
}

type RepeatedTextError struct {
	Source string
	Word   string
	Count  int
}

type NoTranscriptionError struct {
	Source string
	Reason string
}

func (e RepeatedTextError) Error() string {
	return fmt.Sprintf("%s repeated %q %d times", e.Source, e.Word, e.Count)
}

func IsRepeatedTextError(err error) bool {
	var repeated RepeatedTextError
	if errors.As(err, &repeated) {
		return true
	}
	var repeatedPtr *RepeatedTextError
	return errors.As(err, &repeatedPtr)
}

func (e NoTranscriptionError) Error() string {
	return fmt.Sprintf("%s %s", e.Source, e.Reason)
}

func IsNoTranscriptionError(err error) bool {
	var noText NoTranscriptionError
	if errors.As(err, &noText) {
		return true
	}
	var noTextPtr *NoTranscriptionError
	return errors.As(err, &noTextPtr)
}

func IsContentError(err error) bool {
	return IsRepeatedTextError(err) || IsNoTranscriptionError(err)
}

func (e HTTPStatusError) Error() string {
	return fmt.Sprintf("%s transcribe %s returned status %d: %s", e.Provider, e.Speaker, e.StatusCode, e.Body)
}
