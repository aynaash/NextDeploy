package initialcommand

import (
	"fmt"

	"github.com/AlecAivazis/survey/v2"
)

// prompter is the slice of interactive input init needs. The real one talks to
// the terminal through survey; tests use a scripted fake.
type prompter interface {
	Select(message string, options []string) (string, error)
	Confirm(message string, defaultValue bool) (bool, error)
}

// surveyPrompter asks questions on the terminal. opts are passed to every
// survey.AskOne call (for example survey.WithStdio).
type surveyPrompter struct {
	opts []survey.AskOpt
}

// Select asks the user to pick one of options and returns the chosen label.
func (p surveyPrompter) Select(message string, options []string) (string, error) {
	var choice string

	err := survey.AskOne(&survey.Select{Message: message, Options: options}, &choice, p.opts...)
	if err != nil {
		return "", fmt.Errorf("prompt failed: %w", err)
	}

	return choice, nil
}

// Confirm asks a yes/no question with the given default.
func (p surveyPrompter) Confirm(message string, defaultValue bool) (bool, error) {
	answer := defaultValue

	err := survey.AskOne(&survey.Confirm{Message: message, Default: defaultValue}, &answer, p.opts...)
	if err != nil {
		return false, fmt.Errorf("prompt failed: %w", err)
	}

	return answer, nil
}
