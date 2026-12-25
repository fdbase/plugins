package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	// Env32Prefix is the canonical cross-repo prefix for 32-bin audio energy envelope fingerprints.
	Env32Prefix = "env32:v1:"
	// Env32Bins is the fixed number of envelope buckets.
	Env32Bins = 32
	// Env32Zero is the canonical all-zero envelope fingerprint for empty or silent audio.
	Env32Zero = "env32:v1:0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0"
)

// AudioFormat represents a verified audio container format detected from magic bytes.
type AudioFormat string

const (
	AudioFormatWAV  AudioFormat = "wav"
	AudioFormatFLAC AudioFormat = "flac"
	AudioFormatOGG  AudioFormat = "ogg"
	AudioFormatMP3  AudioFormat = "mp3"
	AudioFormatM4A  AudioFormat = "m4a"
)

var (
	// ErrUnsupportedAudioFormat indicates magic-byte inspection rejected the payload.
	ErrUnsupportedAudioFormat = errors.New("unsupported or invalid audio format")
	// ErrInvalidWAV indicates a malformed or unsupported RIFF/WAVE payload.
	ErrInvalidWAV = errors.New("invalid or unsupported WAV payload")
)

var knownM4ABrands = map[string]bool{
	"M4A ": true,
	"M4B ": true,
	"M4P ": true,
	"M4V ": true,
	"mp41": true,
	"mp42": true,
	"isom": true,
	"iso2": true,
	"iso5": true,
	"iso6": true,
	"dash": true,
	"qt  ": true,
	"3gp4": true,
	"3gp5": true,
	"f4a ": true,
}

// ComputeSHA256Hex returns the 64-character lowercase hexadecimal SHA-256 digest of data.
func ComputeSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DetectAudioFormat inspects actual leading magic bytes to validate supported audio containers
// (WAV, FLAC, OGG, MP3, M4A). Content-Type and file extensions are never trusted.
func DetectAudioFormat(data []byte) (AudioFormat, error) {
	if len(data) < 4 {
		return "", fmt.Errorf("%w: payload too short (%d bytes)", ErrUnsupportedAudioFormat, len(data))
	}
	// WAV: "RIFF" <4-byte size> "WAVE"
	if len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WAVE")) {
		return AudioFormatWAV, nil
	}
	// FLAC: "fLaC"
	if bytes.Equal(data[0:4], []byte("fLaC")) {
		return AudioFormatFLAC, nil
	}
	// OGG: "OggS"
	if bytes.Equal(data[0:4], []byte("OggS")) {
		return AudioFormatOGG, nil
	}
	// MP3 with ID3v2 tag: "ID3" + version bytes (< 0xFF)
	if len(data) >= 10 && bytes.Equal(data[0:3], []byte("ID3")) && data[3] < 0xFF && data[4] < 0xFF {
		return AudioFormatMP3, nil
	}
	// MP3 raw MPEG audio frame sync: 11 sync bits (0xFFE0), valid MPEG version (!= 01), valid layer (!= 00).
	if len(data) >= 4 && data[0] == 0xFF && (data[1]&0xE0) == 0xE0 {
		mpegVer := (data[1] >> 3) & 0x03
		layer := (data[1] >> 1) & 0x03
		bitrateIdx := (data[2] >> 4) & 0x0F
		sampleRateIdx := (data[2] >> 2) & 0x03
		if mpegVer != 0x01 && layer != 0x00 && bitrateIdx != 0x0F && sampleRateIdx != 0x03 {
			return AudioFormatMP3, nil
		}
	}
	// M4A / MP4 ISO Base Media File Format: <4-byte box size> "ftyp" <4-byte major brand>
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		boxSize := binary.BigEndian.Uint32(data[0:4])
		brand := string(data[8:12])
		if boxSize >= 12 && knownM4ABrands[brand] {
			return AudioFormatM4A, nil
		}
	}
	return "", fmt.Errorf("%w: magic bytes did not match WAV, FLAC, OGG, MP3, or M4A", ErrUnsupportedAudioFormat)
}

// ComputeEnv32V1 computes the canonical cross-repo 32-bin RMS energy envelope fingerprint
// ("env32:v1:<32 ints 0..255>") from normalized mono float32 PCM samples.
func ComputeEnv32V1(samples []float32) string {
	if len(samples) == 0 {
		return Env32Zero
	}
	f64 := make([]float64, len(samples))
	for i, s := range samples {
		f64[i] = float64(s)
	}
	return ComputeEnv32V1Float64(f64)
}

// ComputeEnv32V1Float64 computes the canonical cross-repo 32-bin RMS energy envelope fingerprint
// using IEEE-754 float64 precision and half-away-from-zero rounding (floor(x + 0.5)).
//
// Specification locked across fdbase (Go), ext-webhook-ingest (Go), fdbase-ios (Swift),
// and fdbase-android (Kotlin):
//   - Non-finite values (NaN / Inf) are replaced with 0.0; finite values are not clamped.
//   - Empty input (n == 0) or maxRMS <= 0.0 yields Env32Zero.
//   - Bucket i in [0..31]: start = (i * n) / 32, end = ((i + 1) * n) / 32.
//     If end <= start (0 < n < 32), rms[i] = abs(samples[min(start, n-1)]).
//     Otherwise rms[i] = sqrt(sum(s*s) / float64(end - start)).
//   - Quantization: b[i] = clamp(int(floor((rms[i]/maxRMS)*255.0 + 0.5)), 0, 255).
func ComputeEnv32V1Float64(samples []float64) string {
	n := len(samples)
	if n == 0 {
		return Env32Zero
	}

	var rms [Env32Bins]float64
	maxRMS := 0.0

	for i := 0; i < Env32Bins; i++ {
		start := (i * n) / Env32Bins
		end := ((i + 1) * n) / Env32Bins
		var val float64
		if end <= start {
			idx := start
			if idx >= n {
				idx = n - 1
			}
			s := sanitizeSample(samples[idx])
			val = math.Abs(s)
		} else {
			sumSq := 0.0
			for j := start; j < end; j++ {
				s := sanitizeSample(samples[j])
				sumSq += s * s
			}
			val = math.Sqrt(sumSq / float64(end-start))
		}
		rms[i] = val
		if val > maxRMS {
			maxRMS = val
		}
	}

	if maxRMS <= 0.0 || math.IsNaN(maxRMS) || math.IsInf(maxRMS, 0) {
		return Env32Zero
	}

	var sb strings.Builder
	sb.Grow(len(Env32Prefix) + 128)
	sb.WriteString(Env32Prefix)
	for i := 0; i < Env32Bins; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		q := int(math.Floor((rms[i]/maxRMS)*255.0 + 0.5))
		if q < 0 {
			q = 0
		} else if q > 255 {
			q = 255
		}
		sb.WriteString(strconv.Itoa(q))
	}
	return sb.String()
}

func sanitizeSample(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0.0
	}
	return v
}

// ParseEnv32V1 parses and validates an "env32:v1:<32 ints 0..255>" fingerprint string.
func ParseEnv32V1(fp string) ([Env32Bins]int, error) {
	var bins [Env32Bins]int
	trimmed := strings.TrimSpace(fp)
	if !strings.HasPrefix(trimmed, Env32Prefix) {
		return bins, fmt.Errorf("invalid fingerprint prefix: expected %q", Env32Prefix)
	}
	parts := strings.Split(strings.TrimPrefix(trimmed, Env32Prefix), ",")
	if len(parts) != Env32Bins {
		return bins, fmt.Errorf("invalid fingerprint bin count: got %d, want %d", len(parts), Env32Bins)
	}
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || v < 0 || v > 255 {
			return bins, fmt.Errorf("invalid fingerprint bin %d: %q", i, p)
		}
		bins[i] = v
	}
	return bins, nil
}

// Env32CosineSimilarity returns the cosine similarity in [0, 1] between two valid env32:v1 fingerprints.
func Env32CosineSimilarity(a, b string) (float64, error) {
	va, err := ParseEnv32V1(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseEnv32V1(b)
	if err != nil {
		return 0, err
	}
	var dot, normA, normB float64
	for i := 0; i < Env32Bins; i++ {
		fa := float64(va[i])
		fb := float64(vb[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA <= 0 || normB <= 0 {
		return 0, nil
	}
	sim := dot / (math.Sqrt(normA) * math.Sqrt(normB))
	if sim < 0 {
		sim = 0
	} else if sim > 1 {
		sim = 1
	}
	return sim, nil
}

// DecodePCM16LEToMonoFloat64 converts little-endian signed 16-bit PCM bytes into normalized mono
// float64 samples (int16 / 32768.0), averaging channels per frame when channels > 1.
func DecodePCM16LEToMonoFloat64(pcm []byte, channels int) []float64 {
	if channels < 1 {
		channels = 1
	}
	frameBytes := channels * 2
	numFrames := len(pcm) / frameBytes
	if numFrames == 0 {
		return nil
	}
	out := make([]float64, numFrames)
	for f := 0; f < numFrames; f++ {
		base := f * frameBytes
		sum := 0.0
		for c := 0; c < channels; c++ {
			off := base + c*2
			s := int16(binary.LittleEndian.Uint16(pcm[off : off+2]))
			sum += float64(s) / 32768.0
		}
		out[f] = sum / float64(channels)
	}
	return out
}

// WAVInfo holds decoded mono PCM samples and stream metadata from a RIFF/WAVE payload.
type WAVInfo struct {
	Samples       []float64
	SampleRate    int
	Channels      int
	BitsPerSample int
	DurationMS    int64
}

// DecodeWAVToMonoFloat64 parses an uncompressed RIFF/WAVE payload (PCM 8/16/24/32-bit or IEEE float32)
// in pure Go without external codecs or cgo.
func DecodeWAVToMonoFloat64(data []byte) (*WAVInfo, error) {
	if len(data) < 44 || !bytes.Equal(data[0:4], []byte("RIFF")) || !bytes.Equal(data[8:12], []byte("WAVE")) {
		return nil, fmt.Errorf("%w: missing RIFF/WAVE header", ErrInvalidWAV)
	}

	var (
		hasFmt        bool
		audioFormat   uint16
		channels      uint16
		sampleRate    uint32
		bitsPerSample uint16
		rawData       []byte
		hasData       bool
	)

	offset := 12
	for offset+8 <= len(data) {
		chunkID := string(data[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		offset += 8
		if chunkSize < 0 || offset > len(data) {
			break
		}
		end := offset + chunkSize
		if end > len(data) {
			// Tolerate truncated trailing data chunk length while keeping strict bounds.
			if chunkID == "data" {
				end = len(data)
			} else {
				return nil, fmt.Errorf("%w: chunk %q exceeds payload size", ErrInvalidWAV, chunkID)
			}
		}

		switch chunkID {
		case "fmt ":
			if end-offset < 16 {
				return nil, fmt.Errorf("%w: fmt chunk too small", ErrInvalidWAV)
			}
			audioFormat = binary.LittleEndian.Uint16(data[offset : offset+2])
			channels = binary.LittleEndian.Uint16(data[offset+2 : offset+4])
			sampleRate = binary.LittleEndian.Uint32(data[offset+4 : offset+8])
			bitsPerSample = binary.LittleEndian.Uint16(data[offset+14 : offset+16])
			// Handle WAVE_FORMAT_EXTENSIBLE (0xFFFE) subformat GUID for PCM / IEEE Float.
			if audioFormat == 0xFFFE && end-offset >= 40 {
				audioFormat = binary.LittleEndian.Uint16(data[offset+24 : offset+26])
			}
			hasFmt = true
		case "data":
			rawData = data[offset:end]
			hasData = true
		}

		offset = end
		// RIFF chunks are word-aligned (padded by 1 byte when chunkSize is odd).
		if chunkSize%2 == 1 && offset < len(data) {
			offset++
		}
	}

	if !hasFmt || !hasData {
		return nil, fmt.Errorf("%w: missing fmt or data chunk", ErrInvalidWAV)
	}
	if channels == 0 || channels > 16 {
		return nil, fmt.Errorf("%w: unsupported channel count %d", ErrInvalidWAV, channels)
	}
	if sampleRate == 0 || sampleRate > 384000 {
		return nil, fmt.Errorf("%w: unsupported sample rate %d", ErrInvalidWAV, sampleRate)
	}

	bytesPerSample := int(bitsPerSample) / 8
	if bytesPerSample <= 0 || int(bitsPerSample)%8 != 0 {
		return nil, fmt.Errorf("%w: unsupported bits per sample %d", ErrInvalidWAV, bitsPerSample)
	}
	frameBytes := int(channels) * bytesPerSample
	numFrames := len(rawData) / frameBytes
	samples := make([]float64, numFrames)

	switch {
	case audioFormat == 1 && bitsPerSample == 16:
		samples = DecodePCM16LEToMonoFloat64(rawData, int(channels))
	case audioFormat == 1 && bitsPerSample == 8:
		for f := 0; f < numFrames; f++ {
			base := f * frameBytes
			sum := 0.0
			for c := 0; c < int(channels); c++ {
				// 8-bit WAV PCM is unsigned [0..255], centered at 128.
				sum += (float64(rawData[base+c]) - 128.0) / 128.0
			}
			samples[f] = sum / float64(channels)
		}
	case audioFormat == 1 && bitsPerSample == 24:
		for f := 0; f < numFrames; f++ {
			base := f * frameBytes
			sum := 0.0
			for c := 0; c < int(channels); c++ {
				off := base + c*3
				v := int32(rawData[off]) | int32(rawData[off+1])<<8 | int32(rawData[off+2])<<16
				if v&0x800000 != 0 {
					v |= ^0xFFFFFF
				}
				sum += float64(v) / 8388608.0
			}
			samples[f] = sum / float64(channels)
		}
	case audioFormat == 1 && bitsPerSample == 32:
		for f := 0; f < numFrames; f++ {
			base := f * frameBytes
			sum := 0.0
			for c := 0; c < int(channels); c++ {
				off := base + c*4
				v := int32(binary.LittleEndian.Uint32(rawData[off : off+4]))
				sum += float64(v) / 2147483648.0
			}
			samples[f] = sum / float64(channels)
		}
	case audioFormat == 3 && bitsPerSample == 32:
		for f := 0; f < numFrames; f++ {
			base := f * frameBytes
			sum := 0.0
			for c := 0; c < int(channels); c++ {
				off := base + c*4
				v := math.Float32frombits(binary.LittleEndian.Uint32(rawData[off : off+4]))
				sum += sanitizeSample(float64(v))
			}
			samples[f] = sum / float64(channels)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported WAV format=%d bits=%d", ErrInvalidWAV, audioFormat, bitsPerSample)
	}

	durationMS := int64(math.Round(float64(len(samples)) * 1000.0 / float64(sampleRate)))
	return &WAVInfo{
		Samples:       samples,
		SampleRate:    int(sampleRate),
		Channels:      int(channels),
		BitsPerSample: int(bitsPerSample),
		DurationMS:    durationMS,
	}, nil
}
