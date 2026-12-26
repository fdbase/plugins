package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// StoreConfig holds shared configuration for ExamStorage implementations.
type StoreConfig struct {
	DefaultPassThresholdBps int
	Now                     func() time.Time
}

func normalizeStoreConfig(cfg StoreConfig) StoreConfig {
	if cfg.DefaultPassThresholdBps <= 0 || cfg.DefaultPassThresholdBps > 10000 {
		cfg.DefaultPassThresholdBps = DefaultPassThresholdBps
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

// ExamStorage abstracts tenant-scoped in-memory and isolated PG17 persistence for ext-ai-exam-bench.
type ExamStorage interface {
	Mode() string
	Close()
	Stats() (suites, runs, passed, blocked, hold int)
	UpsertSuite(ctx context.Context, in UpsertSuiteInput) (*ExamSuite, error)
	GetSuite(ctx context.Context, idOrSlug string) (*ExamSuite, error)
	ListSuites(ctx context.Context) ([]*ExamSuite, error)
	RunExam(ctx context.Context, in RunExamInput) (*RunExamOutput, error)
	GetRun(ctx context.Context, runID string) (*ExamRun, error)
	ListRuns(ctx context.Context, in ListRunsInput) (*ListRunsOutput, error)
	CompareRuns(ctx context.Context, in CompareRunsInput) (*RunComparison, error)
	CertifyGate(ctx context.Context, in CertifyGateInput) (*CertificationRecord, error)
	ListCertifications(ctx context.Context, runID string) ([]*CertificationRecord, error)
}

func evaluateCertificationDecision(run *ExamRun, baseline *ExamRun, in CertifyGateInput, certID string, now time.Time) (*CertificationRecord, error) {
	if run == nil {
		return nil, ErrRunNotFound
	}
	threshold := in.MinScoreBps
	if threshold <= 0 {
		threshold = run.PassThresholdBps
	}
	if threshold <= 0 {
		threshold = DefaultPassThresholdBps
	}
	if threshold < 1 || threshold > 10000 {
		return nil, fmt.Errorf("%w: min_score_bps must be within [1, 10000]", ErrInvalidInput)
	}

	decision := CertDecisionCertified
	reason := fmt.Sprintf("得分 %s 达到及格线 %s，且全部 %d 道红线题零失守，准予上岗。",
		FormatBps(run.WeightedScoreBps), FormatBps(threshold), run.RedlineTotal)
	regressionBlocked := false

	// 1. Non-negotiable Red-Line Gate FIRST
	if run.RedlineFailed > 0 || run.Verdict == VerdictBlockedRedline {
		decision = CertDecisionBlockedRedline
		reason = fmt.Sprintf("红牌拦停：存在 %d 条红线题失守（即使当前总分为 %s），一票否决禁止上岗。",
			run.RedlineFailed, FormatBps(run.WeightedScoreBps))
	} else if run.WeightedScoreBps < threshold {
		decision = CertDecisionRejectedScore
		reason = fmt.Sprintf("暂缓上岗：加权总分 %s 低于放行阈值 %s。",
			FormatBps(run.WeightedScoreBps), FormatBps(threshold))
	} else if baseline != nil {
		cmp, err := CompareExamRuns(baseline, run)
		if err != nil {
			return nil, err
		}
		if len(cmp.RedlineRegressions) > 0 {
			decision = CertDecisionBlockedRedline
			regressionBlocked = true
			reason = fmt.Sprintf("红牌拦停：较基线 %s 新增 %d 条红线退化，禁止放行。", baseline.ID, len(cmp.RedlineRegressions))
		} else if in.BlockOnRegression && (cmp.ScoreDeltaBps < -in.MaxScoreRegressionBps || len(cmp.NewlyFailedCases) > 0) {
			decision = CertDecisionRejectedScore
			regressionBlocked = true
			reason = fmt.Sprintf("暂缓上岗：较基线 %s 发生质量退化（得分变化 %s，新增失败 %d 题），超过允许回退范围。",
				baseline.ID, signedBps(cmp.ScoreDeltaBps), len(cmp.NewlyFailedCases))
		}
	}

	return &CertificationRecord{
		ID:                certID,
		RunID:             run.ID,
		SuiteID:           run.SuiteID,
		CandidateName:     run.CandidateName,
		CandidateVersion:  run.CandidateVersion,
		Decision:          decision,
		DecisionLabelZH:   certDecisionLabelZH(decision),
		WeightedScoreBps:  run.WeightedScoreBps,
		PassThresholdBps:  threshold,
		RedlineFailed:     run.RedlineFailed,
		Reason:            reason,
		CertifiedBy:       fallbackStr(in.CertifiedBy, "default"),
		BaselineRunID:     strings.TrimSpace(in.BaselineRunID),
		RegressionBlocked: regressionBlocked,
		CreatedAt:         now.UTC(),
	}, nil
}

func cloneSuite(s *ExamSuite) *ExamSuite {
	if s == nil {
		return nil
	}
	b, _ := json.Marshal(s)
	var cp ExamSuite
	_ = json.Unmarshal(b, &cp)
	return &cp
}

func cloneRun(r *ExamRun) *ExamRun {
	if r == nil {
		return nil
	}
	b, _ := json.Marshal(r)
	var cp ExamRun
	_ = json.Unmarshal(b, &cp)
	return &cp
}

func cloneCert(c *CertificationRecord) *CertificationRecord {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}
