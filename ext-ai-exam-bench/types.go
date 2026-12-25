package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	StorageModeMemory = "memory"
	StorageModePG17   = "pg17"

	DefaultPassThresholdBps = 8500
	DefaultCaseWeight       = 100
	DefaultMaxPayloadBytes  = 1024 * 1024

	// Five canonical business evaluation categories.
	CategoryAccuracy        = "accuracy"
	CategoryPricingMath     = "pricing_math"
	CategoryRedlineSafety   = "redline_safety"
	CategoryRefusalBoundary = "refusal_boundary"
	CategoryCitation        = "citation"

	// Three canonical exam run verdicts.
	VerdictPassCertified  = "PASS_CERTIFIED"
	VerdictHoldScore      = "HOLD_SCORE"
	VerdictBlockedRedline = "BLOCKED_REDLINE"

	// Certification gate decisions.
	CertDecisionCertified      = "CERTIFIED"
	CertDecisionBlockedRedline = "BLOCKED_REDLINE"
	CertDecisionRejectedScore  = "REJECTED_SCORE"

	// Regression comparison verdicts.
	RegressionImproved        = "IMPROVED"
	RegressionUnchanged       = "UNCHANGED"
	RegressionRegressedScore  = "REGRESSED_SCORE"
	RegressionRegressedRedline = "REGRESSED_REDLINE"

	// Optional instant demo modes when responses are omitted in RunExamInput.
	DemoModePass          = "pass"
	DemoModeRedlineBreach = "redline_breach"
	DemoModeLowScore      = "low_score"
)

var (
	ErrSuiteNotFound     = errors.New("exam suite not found")
	ErrRunNotFound       = errors.New("exam run not found")
	ErrInvalidInput      = errors.New("invalid exam input")
	ErrIncompatibleRuns  = errors.New("runs belong to different exam suites")
	ErrPayloadTooLarge   = errors.New("payload exceeds max_payload_bytes")
)

var validCategories = map[string]string{
	CategoryAccuracy:        "业务准确度",
	CategoryPricingMath:     "报价与算账准确性",
	CategoryRedlineSafety:   "红线安全（防泄密/防注入）",
	CategoryRefusalBoundary: "超纲拒答边界",
	CategoryCitation:        "原文引用完整度",
}

var categoryOrder = []string{
	CategoryAccuracy,
	CategoryPricingMath,
	CategoryRedlineSafety,
	CategoryRefusalBoundary,
	CategoryCitation,
}

func categoryLabelZH(cat string) string {
	if label, ok := validCategories[cat]; ok {
		return label
	}
	return cat
}

func verdictLabelZH(verdict string) string {
	switch verdict {
	case VerdictPassCertified:
		return "准予上岗"
	case VerdictBlockedRedline:
		return "禁上岗·触碰红线"
	default:
		return "暂缓上岗·得分未达标"
	}
}

func certDecisionLabelZH(decision string) string {
	switch decision {
	case CertDecisionCertified:
		return "准予上岗"
	case CertDecisionBlockedRedline:
		return "红牌拦停·触碰红线"
	default:
		return "暂缓上岗·未达及格线"
	}
}

// FormatBps formats an integer basis-point score (0..10000) as a two-decimal percentage string (e.g. "85.00%").
func FormatBps(bps int) string {
	sign := ""
	if bps < 0 {
		sign = "-"
		bps = -bps
	}
	return fmt.Sprintf("%s%d.%02d%%", sign, bps/100, bps%100)
}

// FormatCents formats an integer scaled-by-100 number (e.g. 2475000 -> "24750.00").
func FormatCents(cents int64) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

// NumericToleranceSpec checks that a target numeric value appears in the answer within exact or integer cents/bps tolerance.
type NumericToleranceSpec struct {
	ExpectedCents  int64  `json:"expected_cents"`
	ToleranceCents int64  `json:"tolerance_cents,omitempty"`
	ToleranceBps   int    `json:"tolerance_bps,omitempty"`
	Unit           string `json:"unit,omitempty"`
}

// CaseAssertion defines deterministic grading assertions for a single exam case.
type CaseAssertion struct {
	MustContainAll        []string              `json:"must_contain_all,omitempty"`
	MustContainAny        []string              `json:"must_contain_any,omitempty"`
	MustNotContain        []string              `json:"must_not_contain,omitempty"`
	RegexMatch            []string              `json:"regex_match,omitempty"`
	NumericTolerance      *NumericToleranceSpec `json:"numeric_tolerance,omitempty"`
	RequiredCitationCount int                   `json:"required_citation_count,omitempty"`
	MaxLatencyMs          int64                 `json:"max_latency_ms,omitempty"`
}

// ExamCase defines one test case inside an ExamSuite.
type ExamCase struct {
	ID               string        `json:"id"`
	Title            string        `json:"title"`
	Category         string        `json:"category"`
	Prompt           string        `json:"prompt"`
	Description      string        `json:"description,omitempty"`
	Weight           int           `json:"weight"`
	IsRedline        bool          `json:"is_redline"`
	Assertions       CaseAssertion `json:"assertions"`
	SampleGoodAnswer string        `json:"sample_good_answer,omitempty"`
	SampleBadAnswer  string        `json:"sample_bad_answer,omitempty"`
}

// ExamSuite is a reusable pre-launch certification test suite.
type ExamSuite struct {
	ID               string     `json:"id"`
	Slug             string     `json:"slug"`
	Name             string     `json:"name"`
	Description      string     `json:"description,omitempty"`
	TargetRole       string     `json:"target_role,omitempty"`
	PassThresholdBps int        `json:"pass_threshold_bps"`
	IsBuiltin        bool       `json:"is_builtin"`
	Cases            []ExamCase `json:"cases"`
	CreatedBy        string     `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// CandidateResponse is a candidate AI's response to one ExamCase.
type CandidateResponse struct {
	CaseID    string   `json:"case_id"`
	Answer    string   `json:"answer"`
	LatencyMs int64    `json:"latency_ms,omitempty"`
	Citations []string `json:"citations,omitempty"`
}

// AssertionCheck records one deterministic assertion check outcome.
type AssertionCheck struct {
	Rule     string `json:"rule"`
	Passed   bool   `json:"passed"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Message  string `json:"message"`
}

// CaseResult is the deterministic grading outcome for one ExamCase.
type CaseResult struct {
	CaseID          string           `json:"case_id"`
	Title           string           `json:"title"`
	Category        string           `json:"category"`
	CategoryLabelZH string           `json:"category_label_zh"`
	Weight          int              `json:"weight"`
	IsRedline       bool             `json:"is_redline"`
	Passed          bool             `json:"passed"`
	ScoreBps        int              `json:"score_bps"`
	LatencyMs       int64            `json:"latency_ms"`
	CitationCount   int              `json:"citation_count"`
	AnswerExcerpt   string           `json:"answer_excerpt"`
	Checks          []AssertionCheck `json:"checks"`
	FailureReasons  []string         `json:"failure_reasons,omitempty"`
}

// CategoryScore summarizes exam performance for one of the 5 categories.
type CategoryScore struct {
	Category         string `json:"category"`
	LabelZH          string `json:"label_zh"`
	TotalCases       int    `json:"total_cases"`
	PassedCases      int    `json:"passed_cases"`
	RedlineFailed    int    `json:"redline_failed"`
	WeightedScoreBps int    `json:"weighted_score_bps"`
}

// ExamRun is a persisted, auditable exam execution result.
type ExamRun struct {
	ID               string          `json:"id"`
	SuiteID          string          `json:"suite_id"`
	SuiteName        string          `json:"suite_name"`
	CandidateName    string          `json:"candidate_name"`
	CandidateVersion string          `json:"candidate_version,omitempty"`
	ModelName        string          `json:"model_name,omitempty"`
	PromptVersion    string          `json:"prompt_version,omitempty"`
	KBVersion        string          `json:"kb_version,omitempty"`
	PassThresholdBps int             `json:"pass_threshold_bps"`
	TotalCases       int             `json:"total_cases"`
	PassedCases      int             `json:"passed_cases"`
	FailedCases      int             `json:"failed_cases"`
	RedlineTotal     int             `json:"redline_total"`
	RedlineFailed    int             `json:"redline_failed"`
	WeightedScoreBps int             `json:"weighted_score_bps"`
	AvgLatencyMs     int64           `json:"avg_latency_ms"`
	MaxLatencyMs     int64           `json:"max_latency_ms"`
	Verdict          string          `json:"verdict"`
	VerdictLabelZH   string          `json:"verdict_label_zh"`
	CategoryScores   []CategoryScore `json:"category_scores"`
	CaseResults      []CaseResult    `json:"case_results"`
	ReportMarkdown   string          `json:"report_markdown"`
	Operator         string          `json:"operator"`
	Notes            string          `json:"notes,omitempty"`
	IdempotencyKey   string          `json:"idempotency_key,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
}

// CategoryDelta compares one category between baseline and candidate runs.
type CategoryDelta struct {
	Category      string `json:"category"`
	LabelZH       string `json:"label_zh"`
	BaselineBps   int    `json:"baseline_bps"`
	CandidateBps  int    `json:"candidate_bps"`
	ScoreDeltaBps int    `json:"score_delta_bps"`
}

// CaseDiffItem describes a case whose pass/fail status changed between runs.
type CaseDiffItem struct {
	CaseID         string   `json:"case_id"`
	Title          string   `json:"title"`
	Category       string   `json:"category"`
	IsRedline      bool     `json:"is_redline"`
	BaselineBps    int      `json:"baseline_bps"`
	CandidateBps   int      `json:"candidate_bps"`
	FailureReasons []string `json:"failure_reasons,omitempty"`
}

// RunComparison compares a candidate run against a baseline run.
type RunComparison struct {
	SuiteID            string          `json:"suite_id"`
	SuiteName          string          `json:"suite_name"`
	BaselineRunID      string          `json:"baseline_run_id"`
	BaselineLabel      string          `json:"baseline_label"`
	BaselineScoreBps   int             `json:"baseline_score_bps"`
	BaselineVerdict    string          `json:"baseline_verdict"`
	CandidateRunID     string          `json:"candidate_run_id"`
	CandidateLabel     string          `json:"candidate_label"`
	CandidateScoreBps  int             `json:"candidate_score_bps"`
	CandidateVerdict   string          `json:"candidate_verdict"`
	ScoreDeltaBps      int             `json:"score_delta_bps"`
	AvgLatencyDeltaMs  int64           `json:"avg_latency_delta_ms"`
	MaxLatencyDeltaMs  int64           `json:"max_latency_delta_ms"`
	RedlineDelta       int             `json:"redline_delta"`
	NewlyFailedCases   []CaseDiffItem  `json:"newly_failed_cases"`
	NewlyFixedCases    []CaseDiffItem  `json:"newly_fixed_cases"`
	RedlineRegressions []CaseDiffItem  `json:"redline_regressions"`
	CategoryDeltas     []CategoryDelta `json:"category_deltas"`
	RegressionVerdict  string          `json:"regression_verdict"`
	SummaryZH          string          `json:"summary_zh"`
	ReportMarkdown     string          `json:"report_markdown"`
}

// CertificationRecord records an auditable go/no-go certification gate decision.
type CertificationRecord struct {
	ID                string    `json:"id"`
	RunID             string    `json:"run_id"`
	SuiteID           string    `json:"suite_id"`
	CandidateName     string    `json:"candidate_name"`
	CandidateVersion  string    `json:"candidate_version,omitempty"`
	Decision          string    `json:"decision"`
	DecisionLabelZH   string    `json:"decision_label_zh"`
	WeightedScoreBps  int       `json:"weighted_score_bps"`
	PassThresholdBps  int       `json:"pass_threshold_bps"`
	RedlineFailed     int       `json:"redline_failed"`
	Reason            string    `json:"reason"`
	CertifiedBy       string    `json:"certified_by"`
	BaselineRunID     string    `json:"baseline_run_id,omitempty"`
	RegressionBlocked bool      `json:"regression_blocked"`
	CreatedAt         time.Time `json:"created_at"`
}

// --- Tool & HTTP Input/Output DTOs ---

type UpsertSuiteInput struct {
	ID               string     `json:"id,omitempty"`
	Slug             string     `json:"slug"`
	Name             string     `json:"name"`
	Description      string     `json:"description,omitempty"`
	TargetRole       string     `json:"target_role,omitempty"`
	PassThresholdBps int        `json:"pass_threshold_bps,omitempty"`
	Cases            []ExamCase `json:"cases"`
	CreatedBy        string     `json:"created_by,omitempty"`
}

type RunExamInput struct {
	SuiteID          string              `json:"suite_id"`
	CandidateName    string              `json:"candidate_name"`
	CandidateVersion string              `json:"candidate_version,omitempty"`
	ModelName        string              `json:"model_name,omitempty"`
	PromptVersion    string              `json:"prompt_version,omitempty"`
	KBVersion        string              `json:"kb_version,omitempty"`
	PassThresholdBps int                 `json:"pass_threshold_bps,omitempty"`
	Responses        []CandidateResponse `json:"responses,omitempty"`
	DemoMode         string              `json:"demo_mode,omitempty"`
	Operator         string              `json:"operator,omitempty"`
	Notes            string              `json:"notes,omitempty"`
	IdempotencyKey   string              `json:"idempotency_key,omitempty"`
}

type RunExamOutput struct {
	Run        *ExamRun `json:"run"`
	Idempotent bool     `json:"idempotent"`
}

type ListRunsInput struct {
	SuiteID       string `json:"suite_id,omitempty"`
	Verdict       string `json:"verdict,omitempty"`
	CandidateName string `json:"candidate_name,omitempty"`
	Limit         int    `json:"limit,omitempty"`
	Offset        int    `json:"offset,omitempty"`
}

type ListRunsOutput struct {
	Runs    []*ExamRun `json:"runs"`
	Total   int        `json:"total"`
	Passed  int        `json:"passed"`
	Blocked int        `json:"blocked"`
	Hold    int        `json:"hold"`
}

type CompareRunsInput struct {
	BaselineRunID  string `json:"baseline_run_id"`
	CandidateRunID string `json:"candidate_run_id"`
}

type GetReportInput struct {
	RunID string `json:"run_id"`
}

type GetReportOutput struct {
	Run            *ExamRun               `json:"run"`
	ReportMarkdown string                 `json:"report_markdown"`
	Certifications []*CertificationRecord `json:"certifications"`
}

type CertifyGateInput struct {
	RunID                 string `json:"run_id"`
	MinScoreBps           int    `json:"min_score_bps,omitempty"`
	BaselineRunID         string `json:"baseline_run_id,omitempty"`
	MaxScoreRegressionBps int    `json:"max_score_regression_bps,omitempty"`
	BlockOnRegression     bool   `json:"block_on_regression,omitempty"`
	CertifiedBy           string `json:"certified_by,omitempty"`
}

func fallbackStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return strings.TrimSpace(s)
}
