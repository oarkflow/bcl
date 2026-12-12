package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/oarkflow/bcl"
)

func runProject(args []string) error {
	return runProjectWithOutput(args, os.Stdout)
}

func projectCompileOptions(path string, profile string) *bcl.Options {
	options := &bcl.Options{
		BaseDir:        filepath.Dir(path),
		Profile:        profile,
		ResolveImports: true,
		ResolveModules: true,
		AllowEnv:       true,
		AllowTime:      true,
	}
	start := path
	if !isDir(start) {
		start = filepath.Dir(start)
	}
	if project, err := bcl.FindProject(start); err == nil {
		options.BaseDir = project.Root
		if options.Profile == "" {
			options.Profile = project.DefaultProfile
		}
		options.LockfilePath = filepath.Join(project.Root, filepath.FromSlash(project.Lockfile))
		options.AllowedDatasetRoots = project.DatasetRoots()
	}
	return options
}

func runProjectWithOutput(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: bcl project <init|validate> [path]")
	}
	switch args[0] {
	case "init":
		if len(args) > 2 {
			return errors.New("project init accepts at most one directory")
		}
		dir := "."
		if len(args) == 2 {
			dir = args[1]
		}
		project, err := bcl.InitProject(dir)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "created %s\nentrypoint: %s\n", project.Path, project.DefaultEntrypoint)
		return nil
	case "validate":
		fs := flag.NewFlagSet("project validate", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		jsonOut := fs.Bool("json", false, "emit versioned JSON diagnostics")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() > 1 {
			return errors.New("project validate accepts at most one path")
		}
		path := "."
		if fs.NArg() == 1 {
			path = fs.Arg(0)
		}
		diags, err := bcl.ValidateProject(path)
		if err != nil {
			return err
		}
		if *jsonOut {
			encoder := json.NewEncoder(out)
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(decisionJSONEnvelope{SchemaVersion: decisionJSONVersion, Command: "project validate", Result: map[string]any{"passed": !projectHasErrors(diags), "diagnostics": diags}}); err != nil {
				return err
			}
		} else if len(diags) == 0 {
			fmt.Fprintln(out, "project valid")
		} else {
			for _, diag := range diags {
				fmt.Fprintf(out, "%s: %s\n", diag.Severity, diag.Message)
			}
		}
		if projectHasErrors(diags) {
			return errors.New("project validation failed")
		}
		return nil
	case "test":
		return runProjectTest(args[1:], out)
	default:
		return fmt.Errorf("unknown project command %q (want init, validate, or test)", args[0])
	}
}

func projectHasErrors(diags []bcl.Diagnostic) bool {
	for _, diag := range diags {
		if diag.Severity == "error" {
			return true
		}
	}
	return false
}

type projectScenarioReport struct {
	File   string                      `json:"file"`
	Result *bcl.DecisionScenarioResult `json:"result,omitempty"`
	Error  string                      `json:"error,omitempty"`
}

type projectTestReport struct {
	Project string                  `json:"project"`
	Passed  bool                    `json:"passed"`
	Cases   []projectScenarioReport `json:"cases"`
}

func runProjectTest(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("project test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit versioned JSON results")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("project test accepts at most one path")
	}
	path := "."
	if fs.NArg() == 1 {
		path = fs.Arg(0)
	}
	project, err := bcl.LoadProject(path)
	if err != nil {
		return err
	}
	files, err := project.ScenarioFiles()
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("project has no JSON or YAML scenarios in scenario_dirs")
	}
	programs, err := project.Compile(&bcl.Options{ResolveImports: true, ResolveModules: true})
	if err != nil {
		return err
	}
	programByDecision := map[string]*bcl.DecisionProgram{}
	programPaths := make([]string, 0, len(programs))
	for file := range programs {
		programPaths = append(programPaths, file)
	}
	sort.Strings(programPaths)
	for _, file := range programPaths {
		for id := range programs[file].Decisions {
			if programByDecision[id] == nil {
				programByDecision[id] = programs[file]
			}
		}
	}
	report := projectTestReport{Project: project.Name, Passed: true}
	for _, file := range files {
		scenario, readErr := bcl.ReadDecisionScenarioFile(file)
		caseReport := projectScenarioReport{File: file}
		if readErr != nil {
			caseReport.Error = readErr.Error()
			report.Passed = false
			report.Cases = append(report.Cases, caseReport)
			continue
		}
		program := programByDecision[scenario.Decision]
		if program == nil {
			caseReport.Error = fmt.Sprintf("scenario names unknown decision %q", scenario.Decision)
			report.Passed = false
			report.Cases = append(report.Cases, caseReport)
			continue
		}
		caseReport.Result, readErr = bcl.EvaluateDecisionScenario(program, scenario, projectCompileOptions(file, project.DefaultProfile))
		if readErr != nil {
			caseReport.Error = readErr.Error()
			report.Passed = false
		} else if !caseReport.Result.Passed {
			report.Passed = false
		}
		report.Cases = append(report.Cases, caseReport)
	}
	if *jsonOut {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(decisionJSONEnvelope{SchemaVersion: decisionJSONVersion, Command: "project test", Result: report}); err != nil {
			return err
		}
	} else {
		for _, c := range report.Cases {
			name := filepath.Base(c.File)
			if c.Result != nil && c.Result.Name != "" {
				name = c.Result.Name
			}
			status := "PASS"
			if c.Error != "" || c.Result != nil && !c.Result.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(out, "%s %s\n", status, name)
			if c.Error != "" {
				fmt.Fprintf(out, "  %s\n", c.Error)
			}
		}
		fmt.Fprintf(out, "scenarios: %d passed: %t\n", len(report.Cases), report.Passed)
	}
	if !report.Passed {
		return errors.New("project scenarios failed")
	}
	return nil
}
