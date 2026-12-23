package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/oarkflow/bcl"
)

const decisionJSONVersion = 1

type decisionJSONEnvelope struct {
	SchemaVersion int    `json:"schema_version"`
	Command       string `json:"command"`
	Result        any    `json:"result"`
}

func runDecision(args []string) error {
	return runDecisionWithOutput(args, os.Stdout)
}

func runDecisionWithOutput(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: bcl decision <eval|batch|compare|gates|counterfactual> [flags] <file>")
	}
	switch args[0] {
	case "eval":
		return runDecisionEval(args[1:], out, false)
	case "counterfactual":
		return runDecisionEval(args[1:], out, true)
	case "batch":
		return runDecisionBatch(args[1:], out)
	case "compare":
		return runDecisionCompare(args[1:], out)
	case "gates":
		return runDecisionGates(args[1:], out)
	default:
		return fmt.Errorf("unknown decision command %q (want eval, batch, compare, gates, or counterfactual)", args[0])
	}
}

func decisionFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func decisionCompileOptions(path string) *bcl.Options {
	return projectCompileOptions(path, "")
}

// decisionCompileOptionsWithCaps applies explicit -allow-env/-allow-time
// flags. Defaults (both allowed) preserve historical decision-command
// behaviour; pass -allow-env=false to deny.
func decisionCompileOptionsWithCaps(path string, caps *capabilityFlags) *bcl.Options {
	opts := projectCompileOptions(path, "")
	if caps != nil {
		caps.apply(opts)
	}
	return opts
}

func compileDecision(path string) (*bcl.DecisionProgram, error) {
	return compileDecisionWithCaps(path, nil)
}

func compileDecisionWithCaps(path string, caps *capabilityFlags) (*bcl.DecisionProgram, error) {
	project, projectErr := bcl.FindProject(path)
	if projectErr == nil {
		if isDir(path) {
			var err error
			path, err = project.DefaultEntryFile()
			if err != nil {
				return nil, err
			}
		}
		doc, err := bcl.ParsePath(path)
		if err != nil {
			return nil, err
		}
		return project.CompileDocument(doc, decisionCompileOptionsWithCaps(path, caps))
	} else if !errors.Is(projectErr, bcl.ErrProjectNotFound) {
		return nil, projectErr
	} else if isDir(path) {
		return bcl.CompileDecisionDir(path, decisionCompileOptionsWithCaps(path, caps))
	}
	program, err := bcl.CompileDecisionFile(path, decisionCompileOptionsWithCaps(path, caps))
	if err != nil {
		return nil, fmt.Errorf("compile %s: %w", path, err)
	}
	return program, nil
}

func runDecisionEval(args []string, out io.Writer, counterfactual bool) error {
	name := "decision eval"
	if counterfactual {
		name = "decision counterfactual"
	}
	fs := decisionFlags(name)
	decisionID := fs.String("decision", "", "decision id")
	inputPath := fs.String("input", "", "input JSON file")
	jsonOut := fs.Bool("json", false, "emit versioned JSON")
	caps := addCapabilityFlags(fs, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *decisionID == "" || *inputPath == "" {
		return fmt.Errorf("%s requires -decision, -input, and one BCL file", name)
	}
	caps.capture(fs)
	program, err := compileDecisionWithCaps(fs.Arg(0), caps)
	if err != nil {
		return err
	}
	input, err := bcl.ReadJSONFile(*inputPath)
	if err != nil {
		return err
	}
	var result *bcl.DecisionResult
	if counterfactual {
		result, err = bcl.CounterfactualDecision(program, *decisionID, input, decisionCompileOptionsWithCaps(fs.Arg(0), caps))
	} else {
		result, err = bcl.EvaluateDecision(program, *decisionID, input, decisionCompileOptionsWithCaps(fs.Arg(0), caps))
	}
	if err != nil {
		return err
	}
	command := "eval"
	if counterfactual {
		command = "counterfactual"
	}
	if *jsonOut {
		return writeDecisionJSON(out, command, result)
	}
	fmt.Fprintf(out, "decision: %s\neffect: %s\nallowed: %t\n", result.DecisionID, result.Effect, result.Allowed)
	if result.PolicyID != "" {
		fmt.Fprintf(out, "policy: %s\n", result.PolicyID)
	}
	if result.Reason != "" {
		fmt.Fprintf(out, "reason: %s\n", result.Reason)
	}
	if counterfactual && len(result.Counterfactuals) > 0 {
		fmt.Fprintln(out, "counterfactual suggestions:")
		for _, suggestion := range result.Counterfactuals {
			fmt.Fprintf(out, "  %s (%s): %v -> %v; %s\n", suggestion.RuleID, suggestion.Path, suggestion.Current, suggestion.Target, suggestion.Reason)
		}
	}
	return nil
}

func runDecisionBatch(args []string, out io.Writer) error {
	fs := decisionFlags("decision batch")
	decisionID := fs.String("decision", "", "decision id")
	datasetID := fs.String("dataset", "", "dataset id in the BCL program")
	casesPath := fs.String("cases", "", "JSON file containing an array of decision cases")
	jsonOut := fs.Bool("json", false, "emit versioned JSON")
	caps := addCapabilityFlags(fs, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *decisionID == "" || ((*datasetID == "") == (*casesPath == "")) {
		return errors.New("decision batch requires -decision, exactly one of -dataset or -cases, and one BCL file")
	}
	caps.capture(fs)
	path := fs.Arg(0)
	program, err := compileDecisionWithCaps(path, caps)
	if err != nil {
		return err
	}
	opts := decisionCompileOptionsWithCaps(path, caps)
	var report *bcl.DecisionBatchReport
	if *datasetID != "" {
		report, err = bcl.EvaluateDecisionDataset(program, *decisionID, *datasetID, opts)
	} else {
		var cases []bcl.DecisionBatchCase
		cases, err = readDecisionCases(*casesPath)
		if err == nil && len(cases) == 0 {
			err = errors.New("decision cases file contains no cases")
		}
		if err == nil {
			report, err = bcl.EvaluateDecisionBatch(program, *decisionID, cases, opts)
		}
	}
	if err != nil {
		return err
	}
	if *jsonOut {
		if err := writeDecisionJSON(out, "batch", report); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "decision: %s\ncases: %d\nfailed: %d\n", report.DecisionID, len(report.Cases), report.FailedCount)
		for _, c := range report.Cases {
			status := "PASS"
			if !c.Passed {
				status = "FAIL"
			}
			effect := ""
			if c.Result != nil {
				effect = c.Result.Effect
			}
			fmt.Fprintf(out, "%s %s %s\n", status, c.ID, effect)
		}
	}
	if report.FailedCount > 0 {
		return fmt.Errorf("decision batch failed: %d case(s)", report.FailedCount)
	}
	return nil
}

func runDecisionCompare(args []string, out io.Writer) error {
	fs := decisionFlags("decision compare")
	decisionID := fs.String("decision", "", "decision id")
	datasetID := fs.String("dataset", "", "dataset id in either BCL program")
	casesPath := fs.String("cases", "", "JSON file containing an array of decision cases")
	jsonOut := fs.Bool("json", false, "emit versioned JSON")
	failOnChange := fs.Bool("fail-on-change", false, "return an error when any result changes")
	caps := addCapabilityFlags(fs, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 || *decisionID == "" || ((*datasetID == "") == (*casesPath == "")) {
		return errors.New("decision compare requires -decision, exactly one of -dataset or -cases, and BASE_FILE CANDIDATE_FILE")
	}
	caps.capture(fs)
	base, err := compileDecisionWithCaps(fs.Arg(0), caps)
	if err != nil {
		return err
	}
	candidate, err := compileDecisionWithCaps(fs.Arg(1), caps)
	if err != nil {
		return err
	}
	opts := decisionCompileOptionsWithCaps(fs.Arg(0), caps)
	var report *bcl.DecisionCompareReport
	if *datasetID != "" {
		report, err = bcl.CompareDecisionDataset(base, candidate, *decisionID, *datasetID, opts)
	} else {
		var cases []bcl.DecisionBatchCase
		cases, err = readDecisionCases(*casesPath)
		if err == nil && len(cases) == 0 {
			err = errors.New("decision cases file contains no cases")
		}
		if err == nil {
			report, err = bcl.CompareDecisionBatch(base, candidate, *decisionID, cases, opts)
		}
	}
	if err != nil {
		return err
	}
	if *jsonOut {
		if err := writeDecisionJSON(out, "compare", report); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "decision: %s\nchanged cases: %d\n", report.DecisionID, len(report.ChangedCases))
		for _, c := range report.Cases {
			if !c.Changed {
				continue
			}
			before, after := "<error>", "<error>"
			if c.Base != nil {
				before = c.Base.Effect
			}
			if c.Candidate != nil {
				after = c.Candidate.Effect
			}
			fmt.Fprintf(out, "CHANGED %s %s -> %s\n", c.ID, before, after)
		}
	}
	if *failOnChange && len(report.ChangedCases) > 0 {
		return fmt.Errorf("decision comparison found %d changed case(s)", len(report.ChangedCases))
	}
	return nil
}

func runDecisionGates(args []string, out io.Writer) error {
	fs := decisionFlags("decision gates")
	bundleID := fs.String("bundle", "", "bundle id; empty evaluates every gate")
	jsonOut := fs.Bool("json", false, "emit versioned JSON")
	caps := addCapabilityFlags(fs, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("decision gates requires one BCL file")
	}
	caps.capture(fs)
	path := fs.Arg(0)
	program, err := compileDecisionWithCaps(path, caps)
	if err != nil {
		return err
	}
	report, err := bcl.EvaluateDecisionGates(program, *bundleID, decisionCompileOptionsWithCaps(path, caps))
	if err != nil {
		return err
	}
	if len(report.Results) == 0 {
		return errors.New("no decision gates matched; refusing an empty gate run")
	}
	if *jsonOut {
		if err := writeDecisionJSON(out, "gates", report); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "bundle: %s\npassed: %t\ngates: %d\n", report.BundleID, report.Passed, len(report.Results))
		for _, gate := range report.Results {
			status := "PASS"
			if !gate.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(out, "%s %s\n", status, gate.ID)
			for _, diag := range gate.Diagnostics {
				fmt.Fprintf(out, "  %s\n", diag.Message)
			}
		}
	}
	if !report.Passed {
		return errors.New("one or more decision gates failed")
	}
	return nil
}

func readDecisionCases(path string) ([]bcl.DecisionBatchCase, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cases []bcl.DecisionBatchCase
	if err := json.Unmarshal(data, &cases); err == nil {
		return cases, nil
	}
	var envelope struct {
		Cases []bcl.DecisionBatchCase `json:"cases"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("decode cases %s: %w", path, err)
	}
	return envelope.Cases, nil
}

func writeDecisionJSON(out io.Writer, command string, result any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(decisionJSONEnvelope{SchemaVersion: decisionJSONVersion, Command: command, Result: result})
}
