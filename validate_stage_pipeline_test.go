package bcl

import (
	"strings"
	"testing"
)

func TestStagePipelineSkipsGraphRules(t *testing.T) {
	src := `pipeline "p" {
  notify "stage.completed" { }
  stage "a" {
    action "submit" {
      label "Submit"
      outcome advance
    }
  }
  notify "stage.completed" { }
}
`
	doc, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range Validate(doc, nil) {
		if strings.Contains(d.Message, "entrypoint") || strings.Contains(d.Message, "requires type") || strings.Contains(d.Message, "duplicate") {
			t.Fatalf("unexpected diagnostic: %v", d)
		}
	}
}

func TestStepPipelineStillRequiresEntrypoint(t *testing.T) {
	doc, err := Parse([]byte("pipeline \"p\" {\n  step \"s\" { type action }\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range Validate(doc, nil) {
		if strings.Contains(d.Message, "missing entrypoint") {
			return
		}
	}
	t.Fatal("expected missing entrypoint")
}
