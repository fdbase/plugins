package main

import (
	"bytes"
	"encoding/binary"
	"math"
	"strings"
	"testing"
)

func buildTestWAVPCM16(sampleRate, channels int, samples []int16) []byte {
	dataSize := len(samples) * 2
	buf := bytes.NewBuffer(make([]byte, 0, 44+dataSize))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate*channels*2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels*2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(dataSize))
	for _, s := range samples {
		_ = binary.Write(buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
}

func TestComputeEnv32V1GoldenVectors(t *testing.T) {
	// 1. Empty input -> all zeros.
	if got := ComputeEnv32V1(nil); got != Env32Zero {
		t.Fatalf("empty input: got %q, want %q", got, Env32Zero)
	}

	// 2. 32 zeros -> all zeros.
	zeros := make([]float32, 32)
	if got := ComputeEnv32V1(zeros); got != Env32Zero {
		t.Fatalf("32 zeros: got %q, want %q", got, Env32Zero)
	}

	// 3. 32 x 0.5 -> all 255.
	constHalf := make([]float32, 32)
	for i := range constHalf {
		constHalf[i] = 0.5
	}
	wantAll255 := "env32:v1:" + strings.Repeat("255,", 31) + "255"
	if got := ComputeEnv32V1(constHalf); got != wantAll255 {
		t.Fatalf("32x0.5: got %q, want %q", got, wantAll255)
	}

	// 4. 64 samples: first 32 = 0.5, last 32 = 0.25 -> first 16 bins = 255, last 16 bins = 128.
	step64 := make([]float32, 64)
	for i := 0; i < 32; i++ {
		step64[i] = 0.5
	}
	for i := 32; i < 64; i++ {
		step64[i] = 0.25
	}
	wantStep := "env32:v1:" + strings.Repeat("255,", 16) + strings.Repeat("128,", 15) + "128"
	if got := ComputeEnv32V1(step64); got != wantStep {
		t.Fatalf("step64: got %q, want %q", got, wantStep)
	}

	// 5. Canonical ramp golden vector (n=64, bucket i has 2 samples of float32(i)/31.0).
	ramp64 := make([]float32, 64)
	for i := 0; i < 32; i++ {
		v := float32(i) / 31.0
		ramp64[2*i] = v
		ramp64[2*i+1] = v
	}
	wantRamp := "env32:v1:0,8,16,25,33,41,49,58,66,74,82,90,99,107,115,123,132,140,148,156,165,173,181,189,197,206,214,222,230,239,247,255"
	if got := ComputeEnv32V1(ramp64); got != wantRamp {
		t.Fatalf("ramp64:\n got:  %s\n want: %s", got, wantRamp)
	}

	// 6. Scale invariance: quiet vs loud produces identical envelope and cosine similarity 1.0.
	quiet := make([]float64, 64)
	loud := make([]float64, 64)
	for i := 0; i < 64; i++ {
		quiet[i] = float64(ramp64[i]) * 0.05
		loud[i] = float64(ramp64[i]) * 0.90
	}
	fpQ := ComputeEnv32V1Float64(quiet)
	fpL := ComputeEnv32V1Float64(loud)
	if fpQ != fpL {
		t.Fatalf("expected scale invariance: quiet=%s loud=%s", fpQ, fpL)
	}
	sim, err := Env32CosineSimilarity(fpQ, fpL)
	if err != nil || math.Abs(sim-1.0) > 1e-9 {
		t.Fatalf("expected cosine similarity 1.0, got %v err=%v", sim, err)
	}

	// 7. Short input (0 < n < 32) and non-finite NaN/Inf sanitization.
	short := []float64{math.NaN(), 0.25, math.Inf(1), 0.5, math.Inf(-1)}
	fpShort := ComputeEnv32V1Float64(short)
	bins, err := ParseEnv32V1(fpShort)
	if err != nil {
		t.Fatalf("ParseEnv32V1(short) failed: %v", err)
	}
	if bins[0] != 0 {
		t.Fatalf("expected NaN bucket 0 to be 0, got %d", bins[0])
	}
	maxBin := 0
	for _, b := range bins {
		if b > maxBin {
			maxBin = b
		}
	}
	if maxBin != 255 {
		t.Fatalf("expected peak bin 255 for short non-zero signal, got %d (%s)", maxBin, fpShort)
	}
}

func TestDecodeWAVAndEnv32(t *testing.T) {
	// Build a 16kHz mono PCM16 WAV: first half amplitude 16384 (~0.5), second half 8192 (~0.25).
	samples := make([]int16, 1600) // 100ms at 16kHz
	for i := 0; i < 800; i++ {
		samples[i] = 16384
	}
	for i := 800; i < 1600; i++ {
		samples[i] = 8192
	}
	wav := buildTestWAVPCM16(16000, 1, samples)
	format, err := DetectAudioFormat(wav)
	if err != nil || format != AudioFormatWAV {
		t.Fatalf("DetectAudioFormat WAV failed: format=%q err=%v", format, err)
	}
	info, err := DecodeWAVToMonoFloat64(wav)
	if err != nil {
		t.Fatalf("DecodeWAVToMonoFloat64 failed: %v", err)
	}
	if info.SampleRate != 16000 || info.Channels != 1 || info.DurationMS != 100 {
		t.Fatalf("unexpected WAVInfo: %+v", info)
	}
	fp := ComputeEnv32V1Float64(info.Samples)
	want := "env32:v1:" + strings.Repeat("255,", 16) + strings.Repeat("128,", 15) + "128"
	if fp != want {
		t.Fatalf("WAV env32 mismatch:\n got:  %s\n want: %s", fp, want)
	}

	// Stereo WAV mixdown: L=+16384, R=-16384 cancels to 0 -> Env32Zero.
	stereo := make([]int16, 128)
	for i := 0; i < 64; i++ {
		stereo[2*i] = 16384
		stereo[2*i+1] = -16384
	}
	stereoWAV := buildTestWAVPCM16(16000, 2, stereo)
	stereoInfo, err := DecodeWAVToMonoFloat64(stereoWAV)
	if err != nil {
		t.Fatalf("DecodeWAV stereo failed: %v", err)
	}
	if got := ComputeEnv32V1Float64(stereoInfo.Samples); got != Env32Zero {
		t.Fatalf("expected stereo phase-cancel silence to produce Env32Zero, got %s", got)
	}
}

func TestDetectAudioFormatMagicBytes(t *testing.T) {
	validCases := []struct {
		name string
		data []byte
		want AudioFormat
	}{
		{"WAV", buildTestWAVPCM16(16000, 1, []int16{100, 200}), AudioFormatWAV},
		{"FLAC", []byte("fLaC\x00\x00\x00\x22\x10\x00"), AudioFormatFLAC},
		{"OGG", []byte("OggS\x00\x02\x00\x00\x00\x00"), AudioFormatOGG},
		{"MP3_ID3", []byte("ID3\x03\x00\x00\x00\x00\x00\x10hello"), AudioFormatMP3},
		{"MP3_RawSync", []byte{0xFF, 0xFB, 0x90, 0x64, 0x00, 0x00}, AudioFormatMP3},
		{"M4A", []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'M', '4', 'A', ' ', 0, 0, 0, 0}, AudioFormatM4A},
		{"MP4_isom", []byte{0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0}, AudioFormatM4A},
	}
	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			got, err := DetectAudioFormat(tc.data)
			if err != nil || got != tc.want {
				t.Fatalf("DetectAudioFormat(%s): got (%q, %v), want (%q, nil)", tc.name, got, err, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", []byte("RI")},
		{"HTML", []byte("<html><script>alert(1)</script></html>")},
		{"ELF", []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0, 0, 0, 0, 0}},
		{"PDF", []byte("%PDF-1.7\n1 0 obj\n")},
		{"ZIP", []byte("PK\x03\x04\x14\x00\x00\x00\x08\x00")},
		{"RIFF_AVI", []byte("RIFF\x24\x00\x00\x00AVI LIST")},
		{"UnknownFtyp", []byte{0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p', 'E', 'V', 'I', 'L'}},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			if got, err := DetectAudioFormat(tc.data); err == nil {
				t.Fatalf("expected rejection for %s, got %q", tc.name, got)
			}
		})
	}
}
