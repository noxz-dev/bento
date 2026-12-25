package core

import "time"

// States of a Verdict and of each TestJob in it.
const (
	TestsWaiting     = "waiting" // nothing of the revision has been judged yet
	TestsRunning     = "running"
	TestsPassed      = "passed" // nothing blocks
	TestsFailed      = "failed"
	TestsCouldNotRun = "could_not_run" // of a job; it makes the verdict fail
	TestsSkipped     = "skipped"       // of a job that covers nothing from a branch here
)

// Results of a TestCase. Cases that passed are only counted.
const (
	CaseBroken        = "broken"         // fails here and not on main: the only one that blocks
	CaseFlaky         = "flaky"          // failed in one run and passed in the other
	CaseAlreadyBroken = "already_broken" // fails on main as well
)

// Verdict is what the test jobs say about one revision, compared with main.
type Verdict struct {
	Revision int    `json:"revision"`
	State    string `json:"state"`
	Summary  string `json:"summary"` // one line
	// Attempt grows when somebody asks for the tests again. Only the runs of the
	// same attempt count.
	Attempt    int        `json:"attempt"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	// ComparedWithMain is false when a job has no results of main, so that all its
	// cases count as new.
	ComparedWithMain bool       `json:"compared_with_main"`
	Counts           TestCounts `json:"counts"`
	Jobs             []TestJob  `json:"jobs"`
}

// Final reports whether the tests of the revision are over.
func (v Verdict) Final() bool { return v.State == TestsPassed || v.State == TestsFailed }

// TestCounts counts cases. Total is Passed, Broken, Flaky, AlreadyBroken and
// Skipped together; New is a part of it, Missing is not.
type TestCounts struct {
	Total         int `json:"total"`
	Passed        int `json:"passed"`
	Broken        int `json:"broken"`
	Flaky         int `json:"flaky"`
	AlreadyBroken int `json:"already_broken"`
	Skipped       int `json:"skipped"`
	New           int `json:"new"`     // not known on main
	Missing       int `json:"missing"` // known on main, absent here
}

func (c *TestCounts) Add(o TestCounts) {
	c.Total += o.Total
	c.Passed += o.Passed
	c.Broken += o.Broken
	c.Flaky += o.Flaky
	c.AlreadyBroken += o.AlreadyBroken
	c.Skipped += o.Skipped
	c.New += o.New
	c.Missing += o.Missing
}

// TestJob is the part of a verdict that one job gave.
type TestJob struct {
	Job    string     `json:"job"`
	State  string     `json:"state"`
	Reason string     `json:"reason,omitempty"` // why it waits, was skipped or could not run
	Runs   []string   `json:"runs"`             // JobRun IDs that count, oldest first
	Counts TestCounts `json:"counts"`
	Cases  []TestCase `json:"cases"` // broken, then flaky, then already broken
	// MoreCases is how many of these were left out, because the list is bounded.
	MoreCases int `json:"more_cases,omitempty"`
	// Files are those in the reports of the runs that no case names, beside the
	// JUnit files. MoreFiles is how many were left out.
	Files     []TestFile `json:"files,omitempty"`
	MoreFiles int        `json:"more_files,omitempty"`
	// ComparedWithMain: there are results of main for this job.
	ComparedWithMain bool `json:"compared_with_main"`
}

// CaseID names a test case in the reports of all branches.
type CaseID struct {
	Class string `json:"class,omitempty"`
	Name  string `json:"name"`
}

func (c CaseID) String() string {
	if c.Class == "" {
		return c.Name
	}
	return c.Class + " " + c.Name
}

// TestCase is a case that did not simply pass. Its text comes from a branch.
type TestCase struct {
	CaseID
	Result   string `json:"result"`
	New      bool   `json:"new,omitempty"`       // not known on main
	WholeJob bool   `json:"whole_job,omitempty"` // stands for the job, not for a case in its report
	Message  string `json:"message,omitempty"`
	Run      string `json:"run"` // the JobRun in which it failed
	// Files are the names of files in the report of that run which the case names,
	// for example a screenshot.
	Files []string `json:"files,omitempty"`
}

// TestFile is a file in the report of a run.
type TestFile struct {
	Run  string `json:"run"`
	Name string `json:"name"`
}

// MainTests is which cases pass and fail on main, by job.
type MainTests map[string]MainJob

type MainJob struct {
	Passed []CaseID `json:"passed"`
	Failed []CaseID `json:"failed"`
}
