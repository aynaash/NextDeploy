package initialcommand

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AlecAivazis/survey/v2"
)

// pipePrompter returns a surveyPrompter that reads the scripted keystrokes from
// a pipe and writes its rendering into a temp file.
func pipePrompter(t *testing.T, keystrokes string) surveyPrompter {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := reader.Close()
		if closeErr != nil {
			t.Errorf("close pipe reader: %v", closeErr)
		}
	})

	_, err = writer.WriteString(keystrokes)
	if err != nil {
		t.Fatal(err)
	}

	err = writer.Close()
	if err != nil {
		t.Fatal(err)
	}

	out, err := os.Create(filepath.Join(t.TempDir(), "prompt-output"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := out.Close()
		if closeErr != nil {
			t.Errorf("close prompt output: %v", closeErr)
		}
	})

	return surveyPrompter{opts: []survey.AskOpt{survey.WithStdio(reader, out, out)}}
}

func TestSurveyPrompterSelect(t *testing.T) {
	// Arrow down, then Enter: picks the second option.
	got, err := pipePrompter(t, "\x1b[B\r").Select("Pick one", []string{"first", "second"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}

	if got != "second" {
		t.Errorf("got %q, want second", got)
	}
}

func TestSurveyPrompterSelectEOF(t *testing.T) {
	_, err := pipePrompter(t, "").Select("Pick one", []string{"first"})
	if err == nil {
		t.Fatal("expected an error when input ends")
	}
}

// Confirm's success path is not tested here: survey's cursor-position query
// drains the whole pipe into a throwaway buffer, so scripted keystrokes for the
// answer itself are lost. The error path still exercises the AskOne wiring.
func TestSurveyPrompterConfirmEOF(t *testing.T) {
	_, err := pipePrompter(t, "").Confirm("Sure?", false)
	if err == nil {
		t.Fatal("expected an error when input ends")
	}
}
