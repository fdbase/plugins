package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// MaxMeetingsAudioBytes is the hard upload cap enforced by FDBase mod-meetings (64 MiB).
	MaxMeetingsAudioBytes int64 = 64 << 20
	// MaxDirectASRAudioBytes is the non-WAV direct upstream ASR cap (24 MiB).
	MaxDirectASRAudioBytes int64 = 24 << 20

	// DefaultOpusBitrateKbps is the primary 16kHz mono Opus target (~14.4 MiB/hour).
	DefaultOpusBitrateKbps = 32
	// FallbackOpusBitrateKbps is the fallback bitrate when 32k output exceeds 24 MiB.
	FallbackOpusBitrateKbps = 24

	// MaxSinglePassDurationMS is the 4-hour threshold above which recordings should be VAD-chunked.
	MaxSinglePassDurationMS int64 = 4 * 60 * 60 * 1000
	// DefaultVADMinChunkMS is the minimum preferred VAD chunk length (10 minutes).
	DefaultVADMinChunkMS int64 = 10 * 60 * 1000
	// DefaultVADTargetChunkMS is the target VAD chunk length (12 minutes).
	DefaultVADTargetChunkMS int64 = 12 * 60 * 1000
	// DefaultVADMaxChunkMS is the maximum preferred VAD chunk length (15 minutes).
	DefaultVADMaxChunkMS int64 = 15 * 60 * 1000
)

var (
	// ErrFFmpegUnavailable indicates that ffmpeg is not installed or not found on PATH.
	ErrFFmpegUnavailable = errors.New("ffmpeg binary unavailable")
	// ErrAudioTooLarge indicates that even after fallback re-encoding the audio exceeds 64 MiB.
	ErrAudioTooLarge = errors.New("slimmed audio exceeds 64 MiB limit; use VAD chunking")

	reSilenceStart = regexp.MustCompile(`silence_start:\s*([0-9]+(?:\.[0-9]+)?)`)
	reSilenceEnd   = regexp.MustCompile(`silence_end:\s*([0-9]+(?:\.[0-9]+)?)`)
)

// AudioError is a structured error returned by audio slimming and VAD helpers.
type AudioError struct {
	Code        string
	Message     string
	ActionHint  string
	OutputBytes int64
	LimitBytes  int64
	Err         error
}

func (e *AudioError) Error() string {
	if e == nil {
		return ""
	}
	if e.ActionHint != "" {
		return fmt.Sprintf("[%s] %s (%s)", e.Code, e.Message, e.ActionHint)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func (e *AudioError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// AudioCommandRunner abstracts ffmpeg subprocess execution for unit testing.
type AudioCommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout []byte, stderr []byte, err error)
}

type execAudioCommandRunner struct{}

func (execAudioCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

// AudioSlimmer encapsulates ffmpeg detection, Opus transcoding, and VAD chunk splitting.
type AudioSlimmer struct {
	LookPath func(file string) (string, error)
	Runner   AudioCommandRunner
	Stat     func(name string) (os.FileInfo, error)
}

// NewAudioSlimmer returns an AudioSlimmer backed by the local OS environment.
func NewAudioSlimmer() *AudioSlimmer {
	return &AudioSlimmer{
		LookPath: exec.LookPath,
		Runner:   execAudioCommandRunner{},
		Stat:     os.Stat,
	}
}

func (s *AudioSlimmer) lookPath(file string) (string, error) {
	if s != nil && s.LookPath != nil {
		return s.LookPath(file)
	}
	return exec.LookPath(file)
}

func (s *AudioSlimmer) runner() AudioCommandRunner {
	if s != nil && s.Runner != nil {
		return s.Runner
	}
	return execAudioCommandRunner{}
}

func (s *AudioSlimmer) stat(name string) (os.FileInfo, error) {
	if s != nil && s.Stat != nil {
		return s.Stat(name)
	}
	return os.Stat(name)
}

// DetectFFmpeg locates an optional ffmpeg binary on PATH.
// If unavailable, it returns a structured AudioError wrapping ErrFFmpegUnavailable.
func DetectFFmpeg() (string, error) {
	return NewAudioSlimmer().DetectFFmpeg()
}

// DetectFFmpeg locates an optional ffmpeg binary using the slimmer's LookPath function.
func (s *AudioSlimmer) DetectFFmpeg() (string, error) {
	bin, err := s.lookPath("ffmpeg")
	if err != nil || strings.TrimSpace(bin) == "" {
		return "", &AudioError{
			Code:       "FFMPEG_UNAVAILABLE",
			Message:    "ffmpeg binary not found in PATH",
			ActionHint: "use transcript/document import, desktop watch-folder slimming, or Tier 3 image with ffmpeg",
			Err:        ErrFFmpegUnavailable,
		}
	}
	return bin, nil
}

// AudioSlimResult describes the outcome of SlimAudioToOpus.
type AudioSlimResult struct {
	InputPath             string   `json:"input_path"`
	OutputPath            string   `json:"output_path"`
	OutputBytes           int64    `json:"output_bytes"`
	BitrateKbps           int      `json:"bitrate_kbps"`
	UsedFallback          bool     `json:"used_fallback"`
	ExceedsDirectASRLimit bool     `json:"exceeds_direct_asr_limit"`
	ExceedsMeetingsLimit  bool     `json:"exceeds_meetings_limit"`
	NeedsVADChunking      bool     `json:"needs_vad_chunking"`
	CommandArgs           []string `json:"command_args"`
}

// BuildSlimOpusArgs constructs the exact deterministic ffmpeg argument list for 16kHz mono Opus slimming.
func BuildSlimOpusArgs(inPath, outPath string, bitrateKbps int) []string {
	if bitrateKbps <= 0 {
		bitrateKbps = DefaultOpusBitrateKbps
	}
	return []string{
		"-y",
		"-i", inPath,
		"-vn",
		"-ac", "1",
		"-ar", "16000",
		"-c:a", "libopus",
		"-b:a", fmt.Sprintf("%dk", bitrateKbps),
		outPath,
	}
}

// SlimAudioToOpus transcodes an input audio/video file to 16kHz mono 32k Opus, falling back to 24k
// if the initial output exceeds 24 MiB, and checking the 64 MiB mod-meetings hard limit.
func SlimAudioToOpus(ctx context.Context, inPath, outPath string) (*AudioSlimResult, error) {
	return NewAudioSlimmer().SlimAudioToOpus(ctx, inPath, outPath)
}

// SlimAudioToOpus runs the two-step 32k -> 24k Opus slimming pipeline via the configured runner.
func (s *AudioSlimmer) SlimAudioToOpus(ctx context.Context, inPath, outPath string) (*AudioSlimResult, error) {
	if strings.TrimSpace(inPath) == "" || strings.TrimSpace(outPath) == "" {
		return nil, &AudioError{
			Code:    "INVALID_AUDIO_PATH",
			Message: "input and output paths are required",
		}
	}
	bin, err := s.DetectFFmpeg()
	if err != nil {
		return nil, err
	}

	bitrate := DefaultOpusBitrateKbps
	args := BuildSlimOpusArgs(inPath, outPath, bitrate)
	if _, stderr, runErr := s.runner().Run(ctx, bin, args...); runErr != nil {
		return nil, &AudioError{
			Code:    "FFMPEG_EXEC_FAILED",
			Message: fmt.Sprintf("ffmpeg 32k transcode failed: %s", truncateStderr(stderr)),
			Err:     runErr,
		}
	}

	fi, err := s.stat(outPath)
	if err != nil {
		return nil, &AudioError{
			Code:    "OUTPUT_STAT_FAILED",
			Message: "failed to inspect slimmed audio output",
			Err:     err,
		}
	}
	sizeBytes := fi.Size()
	usedFallback := false

	// If output exceeds the 24 MiB direct ASR cap, retry at 24 kbps.
	if sizeBytes > MaxDirectASRAudioBytes {
		bitrate = FallbackOpusBitrateKbps
		args = BuildSlimOpusArgs(inPath, outPath, bitrate)
		if _, stderr, runErr := s.runner().Run(ctx, bin, args...); runErr != nil {
			return nil, &AudioError{
				Code:    "FFMPEG_FALLBACK_FAILED",
				Message: fmt.Sprintf("ffmpeg 24k fallback transcode failed: %s", truncateStderr(stderr)),
				Err:     runErr,
			}
		}
		fi, err = s.stat(outPath)
		if err != nil {
			return nil, &AudioError{
				Code:    "OUTPUT_STAT_FAILED",
				Message: "failed to inspect 24k fallback audio output",
				Err:     err,
			}
		}
		sizeBytes = fi.Size()
		usedFallback = true
	}

	res := &AudioSlimResult{
		InputPath:             inPath,
		OutputPath:            outPath,
		OutputBytes:           sizeBytes,
		BitrateKbps:           bitrate,
		UsedFallback:          usedFallback,
		ExceedsDirectASRLimit: sizeBytes > MaxDirectASRAudioBytes,
		ExceedsMeetingsLimit:  sizeBytes > MaxMeetingsAudioBytes,
		NeedsVADChunking:      sizeBytes > MaxMeetingsAudioBytes,
		CommandArgs:           args,
	}

	if res.ExceedsMeetingsLimit {
		return res, &AudioError{
			Code:        "AUDIO_EXCEEDS_64MIB",
			Message:     fmt.Sprintf("slimmed audio is %d bytes, exceeding 64 MiB limit even at %dk", sizeBytes, bitrate),
			ActionHint:  "split into 10-15 minute VAD chunks with PlanVADChunks and stitch offsets after ASR",
			OutputBytes: sizeBytes,
			LimitBytes:  MaxMeetingsAudioBytes,
			Err:         ErrAudioTooLarge,
		}
	}

	return res, nil
}

// SilenceInterval represents a detected silence region in milliseconds.
type SilenceInterval struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
}

// MidpointMS returns the midpoint timestamp of the silence interval.
func (si SilenceInterval) MidpointMS() int64 {
	if si.EndMS <= si.StartMS {
		return si.StartMS
	}
	return si.StartMS + (si.EndMS-si.StartMS)/2
}

// DurationMS returns the length of the silence interval in milliseconds.
func (si SilenceInterval) DurationMS() int64 {
	if si.EndMS <= si.StartMS {
		return 0
	}
	return si.EndMS - si.StartMS
}

// VADChunkOptions configures silence-aware audio splitting for long (>4h) recordings.
type VADChunkOptions struct {
	MinChunkMS    int64
	TargetChunkMS int64
	MaxChunkMS    int64
	OutputDir     string
	BaseName      string
	Extension     string
}

func (o VADChunkOptions) normalized() VADChunkOptions {
	if o.MinChunkMS <= 0 {
		o.MinChunkMS = DefaultVADMinChunkMS
	}
	if o.MaxChunkMS <= 0 {
		o.MaxChunkMS = DefaultVADMaxChunkMS
	}
	if o.MaxChunkMS < o.MinChunkMS {
		o.MaxChunkMS = o.MinChunkMS
	}
	if o.TargetChunkMS <= 0 {
		o.TargetChunkMS = DefaultVADTargetChunkMS
	}
	if o.TargetChunkMS < o.MinChunkMS {
		o.TargetChunkMS = o.MinChunkMS
	}
	if o.TargetChunkMS > o.MaxChunkMS {
		o.TargetChunkMS = o.MaxChunkMS
	}
	if strings.TrimSpace(o.BaseName) == "" {
		o.BaseName = "chunk"
	}
	ext := strings.TrimSpace(o.Extension)
	if ext == "" {
		ext = ".ogg"
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	o.Extension = ext
	return o
}

// AudioChunkPlan describes a single VAD-aligned audio slice and its global offset for stitching.
type AudioChunkPlan struct {
	Index         int    `json:"index"`
	StartMS       int64  `json:"start_ms"`
	EndMS         int64  `json:"end_ms"`
	OffsetStartMS int64  `json:"offset_start_ms"`
	DurationMS    int64  `json:"duration_ms"`
	OutputPath    string `json:"output_path,omitempty"`
}

// NeedsVADSplit reports whether a recording exceeds the 4-hour single-pass duration threshold
// or the 64 MiB upload cap.
func NeedsVADSplit(durationMS, fileSizeBytes int64) bool {
	return durationMS > MaxSinglePassDurationMS || fileSizeBytes > MaxMeetingsAudioBytes
}

// PlanVADChunks divides a long recording into 10-15 minute chunks aligned on detected silence
// boundaries whenever available, recording offset_start_ms on every chunk for exact stitching.
func PlanVADChunks(totalDurationMS int64, silences []SilenceInterval, opts VADChunkOptions) []AudioChunkPlan {
	if totalDurationMS <= 0 {
		return nil
	}
	opts = opts.normalized()

	sorted := make([]SilenceInterval, 0, len(silences))
	for _, s := range silences {
		if s.StartMS < 0 {
			s.StartMS = 0
		}
		if s.EndMS > totalDurationMS {
			s.EndMS = totalDurationMS
		}
		if s.EndMS >= s.StartMS {
			sorted = append(sorted, s)
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].StartMS == sorted[j].StartMS {
			return sorted[i].EndMS < sorted[j].EndMS
		}
		return sorted[i].StartMS < sorted[j].StartMS
	})

	var plans []AudioChunkPlan
	var cursor int64
	idx := 0

	for cursor < totalDurationMS {
		remaining := totalDurationMS - cursor
		var cutMS int64

		if remaining <= opts.MaxChunkMS {
			cutMS = totalDurationMS
		} else {
			winMin := cursor + opts.MinChunkMS
			winMax := cursor + opts.MaxChunkMS
			if winMax > totalDurationMS {
				winMax = totalDurationMS
			}
			target := cursor + opts.TargetChunkMS
			if target > totalDurationMS {
				target = totalDurationMS
			}

			bestMid := int64(-1)
			bestDist := int64(math.MaxInt64)
			bestDur := int64(-1)

			for _, si := range sorted {
				mid := si.MidpointMS()
				if mid < winMin {
					continue
				}
				if mid > winMax {
					break
				}
				// Avoid leaving an excessively tiny tail (< 2 min) if we can include it, or keep balanced.
				dist := absInt64(mid - target)
				dur := si.DurationMS()
				if dist < bestDist || (dist == bestDist && dur > bestDur) {
					bestMid = mid
					bestDist = dist
					bestDur = dur
				}
			}

			if bestMid > cursor {
				cutMS = bestMid
			} else {
				cutMS = target
			}
		}

		if cutMS <= cursor {
			cutMS = totalDurationMS
		}

		outName := fmt.Sprintf("%s-%03d%s", opts.BaseName, idx, opts.Extension)
		outPath := outName
		if opts.OutputDir != "" {
			outPath = filepath.Join(opts.OutputDir, outName)
		}

		plans = append(plans, AudioChunkPlan{
			Index:         idx,
			StartMS:       cursor,
			EndMS:         cutMS,
			OffsetStartMS: cursor,
			DurationMS:    cutMS - cursor,
			OutputPath:    outPath,
		})
		idx++
		cursor = cutMS
	}

	return plans
}

// BuildSilenceDetectArgs builds the ffmpeg silencedetect invocation for finding VAD split points.
func BuildSilenceDetectArgs(inPath string, noiseDB int, minSilenceSec float64) []string {
	if noiseDB == 0 {
		noiseDB = -35
	}
	if noiseDB > 0 {
		noiseDB = -noiseDB
	}
	if minSilenceSec <= 0 {
		minSilenceSec = 0.6
	}
	filter := fmt.Sprintf("silencedetect=noise=%ddB:d=%.2f", noiseDB, minSilenceSec)
	return []string{"-i", inPath, "-af", filter, "-f", "null", "-"}
}

// ParseFFmpegSilenceDetect parses silence_start / silence_end lines from ffmpeg stderr into milliseconds.
func ParseFFmpegSilenceDetect(stderr string) []SilenceInterval {
	var intervals []SilenceInterval
	var pendingStart int64 = -1

	for _, line := range strings.Split(stderr, "\n") {
		if m := reSilenceStart.FindStringSubmatch(line); len(m) == 2 {
			if sec, err := strconv.ParseFloat(m[1], 64); err == nil {
				pendingStart = int64(math.Round(sec * 1000))
			}
		}
		if m := reSilenceEnd.FindStringSubmatch(line); len(m) == 2 {
			if sec, err := strconv.ParseFloat(m[1], 64); err == nil {
				endMS := int64(math.Round(sec * 1000))
				startMS := pendingStart
				if startMS < 0 {
					startMS = endMS
				}
				if endMS >= startMS {
					intervals = append(intervals, SilenceInterval{
						StartMS: startMS,
						EndMS:   endMS,
					})
				}
				pendingStart = -1
			}
		}
	}
	return intervals
}

// BuildExtractChunkArgs builds ffmpeg args to extract a single VAD chunk as 16kHz mono Opus.
func BuildExtractChunkArgs(inPath string, chunk AudioChunkPlan, bitrateKbps int) []string {
	if bitrateKbps <= 0 {
		bitrateKbps = DefaultOpusBitrateKbps
	}
	startSec := fmt.Sprintf("%.3f", float64(chunk.StartMS)/1000.0)
	durSec := fmt.Sprintf("%.3f", float64(chunk.DurationMS)/1000.0)
	return []string{
		"-y",
		"-ss", startSec,
		"-t", durSec,
		"-i", inPath,
		"-vn",
		"-ac", "1",
		"-ar", "16000",
		"-c:a", "libopus",
		"-b:a", fmt.Sprintf("%dk", bitrateKbps),
		chunk.OutputPath,
	}
}

// DetectSilences invokes ffmpeg silencedetect on inPath and returns parsed silence intervals.
func (s *AudioSlimmer) DetectSilences(ctx context.Context, inPath string, noiseDB int, minSilenceSec float64) ([]SilenceInterval, error) {
	if strings.TrimSpace(inPath) == "" {
		return nil, &AudioError{Code: "INVALID_AUDIO_PATH", Message: "input path is required"}
	}
	bin, err := s.DetectFFmpeg()
	if err != nil {
		return nil, err
	}
	args := BuildSilenceDetectArgs(inPath, noiseDB, minSilenceSec)
	_, stderr, runErr := s.runner().Run(ctx, bin, args...)
	if runErr != nil {
		return nil, &AudioError{
			Code:    "FFMPEG_SILENCE_DETECT_FAILED",
			Message: fmt.Sprintf("ffmpeg silencedetect failed: %s", truncateStderr(stderr)),
			Err:     runErr,
		}
	}
	return ParseFFmpegSilenceDetect(string(stderr)), nil
}

// SplitAudioByVADChunks materializes each planned chunk to its OutputPath using ffmpeg.
func (s *AudioSlimmer) SplitAudioByVADChunks(ctx context.Context, inPath string, chunks []AudioChunkPlan, bitrateKbps int) error {
	if strings.TrimSpace(inPath) == "" {
		return &AudioError{Code: "INVALID_AUDIO_PATH", Message: "input path is required"}
	}
	if len(chunks) == 0 {
		return nil
	}
	bin, err := s.DetectFFmpeg()
	if err != nil {
		return err
	}
	for _, ch := range chunks {
		if strings.TrimSpace(ch.OutputPath) == "" {
			return &AudioError{
				Code:    "INVALID_CHUNK_PATH",
				Message: fmt.Sprintf("chunk %d has empty output path", ch.Index),
			}
		}
		args := BuildExtractChunkArgs(inPath, ch, bitrateKbps)
		if _, stderr, runErr := s.runner().Run(ctx, bin, args...); runErr != nil {
			return &AudioError{
				Code:    "FFMPEG_SPLIT_FAILED",
				Message: fmt.Sprintf("ffmpeg split chunk %d failed: %s", ch.Index, truncateStderr(stderr)),
				Err:     runErr,
			}
		}
	}
	return nil
}

// TimedChunkSegment is a minimal timestamped utterance returned by an ASR worker for one VAD chunk.
type TimedChunkSegment struct {
	SpeakerID   string
	SpeakerName string
	StartMS     int64
	EndMS       int64
	Text        string
}

// ChunkTranscriptResult pairs a VAD chunk's offset_start_ms with its local-offset ASR segments.
type ChunkTranscriptResult struct {
	ChunkIndex    int
	OffsetStartMS int64
	Segments      []TimedChunkSegment
}

// StitchChunkTimestamps applies each chunk's offset_start_ms to its local ASR segment timestamps
// and returns globally ordered, monotonic segments.
func StitchChunkTimestamps(chunks []ChunkTranscriptResult) []TimedChunkSegment {
	ordered := make([]ChunkTranscriptResult, len(chunks))
	copy(ordered, chunks)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].OffsetStartMS == ordered[j].OffsetStartMS {
			return ordered[i].ChunkIndex < ordered[j].ChunkIndex
		}
		return ordered[i].OffsetStartMS < ordered[j].OffsetStartMS
	})

	var merged []TimedChunkSegment
	for _, ch := range ordered {
		for _, seg := range ch.Segments {
			start := ch.OffsetStartMS + seg.StartMS
			end := ch.OffsetStartMS + seg.EndMS
			if start < 0 {
				start = 0
			}
			if end < start {
				end = start
			}
			merged = append(merged, TimedChunkSegment{
				SpeakerID:   seg.SpeakerID,
				SpeakerName: seg.SpeakerName,
				StartMS:     start,
				EndMS:       end,
				Text:        seg.Text,
			})
		}
	}

	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].StartMS == merged[j].StartMS {
			return merged[i].EndMS < merged[j].EndMS
		}
		return merged[i].StartMS < merged[j].StartMS
	})
	return merged
}

func truncateStderr(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 240 {
		return s[len(s)-240:]
	}
	return s
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
