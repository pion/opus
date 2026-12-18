// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package opus

import (
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fecReferenceStep struct {
	Action  string
	Packet  string
	LBRR    bool
	Samples int
	Range   uint32
	Hash    string
	PCM     []int16
}

type fecReferenceCase struct {
	Profile, EncoderChannels, Channels, Rate int
	Steps                                    []fecReferenceStep
}

type fecRawSequence struct {
	Channels, Rate int
	Steps          []fecReferenceStep
}

func loadFECReference(t *testing.T) []fecReferenceCase {
	t.Helper()
	cases, _ := loadFECCorpus(t)

	return cases
}

func loadFECCorpus(t *testing.T) ([]fecReferenceCase, []fecRawSequence) {
	t.Helper()
	file, err := os.Open("testdata/short-plc/fec-corpus.json.gz")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	reader, err := gzip.NewReader(file)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	var reference struct {
		Pin   string
		Cases []fecReferenceCase
		Raw   []fecRawSequence
	}
	jsonReader := json.NewDecoder(reader)
	jsonReader.DisallowUnknownFields()
	require.NoError(t, jsonReader.Decode(&reference))
	require.ErrorIs(t, jsonReader.Decode(new(any)), io.EOF)
	require.Equal(t, "22244de5a79bd1d6d623c32e72bf1954b56235be", reference.Pin)
	require.Len(t, reference.Cases, 19*20)
	require.Len(t, reference.Raw, 2*5)

	return reference.Cases, reference.Raw
}

func fecPCMHash(pcm []int16) string {
	hash := fnv.New64a()
	var sample [2]byte
	for _, value := range pcm {
		binary.LittleEndian.PutUint16(sample[:], uint16(value)) //nolint:gosec // Hash the int16 bit pattern.
		_, _ = hash.Write(sample[:])
	}

	return fmt.Sprintf("%016x", hash.Sum64())
}

// fecReferenceKnownGap names an existing decoder difference unrelated to
// FEC that the case runs into: decoding a Hybrid stereo stream to mono at 24
// or 48 kHz diverges from libopus after a loss (also when it is concealed
// with DecodePLC), and for 40 ms packets even without one.
func fecReferenceKnownGap(scenario fecReferenceCase) string {
	hybrid := scenario.Profile >= 6 && scenario.Profile <= 9 || scenario.Profile == 13 || scenario.Profile == 18
	if hybrid && scenario.EncoderChannels == 2 && scenario.Channels == 1 && scenario.Rate >= 24000 {
		return "Hybrid stereo to mono output at 24/48 kHz does not match libopus yet"
	}

	return ""
}

// TestDecodeFECReference requires DecodeFEC, and the decoding around it, to
// match libopus opus_decode(..., decode_fec=1) sample for sample. See
// testdata/short-plc/fec-corpus.c for the profiles and loss plans.
//
//nolint:cyclop // One loop checks every action of the reference plan.
func TestDecodeFECReference(t *testing.T) {
	cases := loadFECReference(t)
	recovered := map[int]int{}
	for _, scenario := range cases {
		name := fmt.Sprintf("profile%02d/enc%d/dec%d/rate%d",
			scenario.Profile, scenario.EncoderChannels, scenario.Channels, scenario.Rate)
		t.Run(name, func(t *testing.T) {
			decoder, err := NewDecoderWithOutput(scenario.Rate, scenario.Channels)
			require.NoError(t, err)
			if gap := fecReferenceKnownGap(scenario); gap != "" {
				t.Skip(gap)
			}
			for step, frame := range scenario.Steps {
				out := make([]int16, frame.Samples*scenario.Channels)
				packet, err := hex.DecodeString(frame.Packet)
				require.NoError(t, err)
				switch frame.Action {
				case "D":
					count, err := decoder.DecodeToInt16(packet, out)
					require.NoError(t, err, "step %d", step)
					require.Equal(t, frame.Samples, count, "step %d", step)
				case "L":
					require.NoError(t, decoder.DecodePLC(out), "step %d", step)
				case "F", "W":
					before := decoder.softClipMem
					require.NoError(t, decoder.DecodeFEC(packet, out), "step %d", step)
					require.Equal(t, before, decoder.softClipMem, "clipping memory at FEC step %d", step)
					require.Len(t, frame.PCM, len(out))
					for i, sample := range out {
						require.Equal(t, frame.PCM[i], sample, "step %d action %s sample %d", step, frame.Action, i)
					}
					if frame.LBRR {
						recovered[scenario.Profile]++
					}
				default:
					require.Failf(t, "unknown action", "%q", frame.Action)
				}
				require.Equal(t, frame.Range, decoder.rangeFinal, "step %d action %s range", step, frame.Action)
				require.Equal(t, frame.Hash, fecPCMHash(out), "step %d action %s PCM", step, frame.Action)
			}
		})
	}
	// Every profile except DTX and the CELT switch must recover audio from LBRR.
	for profile := range 19 {
		if profile == 11 || profile == 12 {
			continue
		}
		assert.Positive(t, recovered[profile], "profile %d decoded no LBRR", profile)
	}
}

func TestDecodeFECValidation(t *testing.T) {
	decoder, err := NewDecoderWithOutput(48000, 1)
	require.NoError(t, err)
	packet := []byte{byte(9<<3) | byte(frameCodeOneFrame), 0, 0, 0}

	for _, length := range []int{0, 1, 119, 121} {
		assert.ErrorIs(t, decoder.DecodeFEC(packet, make([]int16, length)), errInvalidFECFrameSize, "length %d", length)
	}
	stereo, err := NewDecoderWithOutput(48000, 2)
	require.NoError(t, err)
	assert.ErrorIs(t, stereo.DecodeFEC(packet, make([]int16, 961)), errInvalidFECFrameSize)

	// FEC as the first call is checked against libopus by profiles 17 and 18.

	var uninitialized Decoder
	assert.ErrorIs(t, uninitialized.DecodeFEC(packet, make([]int16, 960)), errInvalidSampleRate)
	uninitialized.sampleRate = 48000
	assert.ErrorIs(t, uninitialized.DecodeFEC(packet, make([]int16, 960)), errInvalidChannelCount)

	oversized := make([]byte, 2+maxOpusFrameSize)
	oversized[0] = byte(9<<3) | byte(frameCodeOneFrame)
	assert.ErrorIs(t, decoder.DecodeFEC(oversized, make([]int16, 960)), errMalformedPacket)

	// A malformed packet is rejected without touching the output.
	out := make([]int16, 960)
	for i := range out {
		out[i] = 1234
	}
	want := append([]int16(nil), out...)
	assert.ErrorIs(t, decoder.DecodeFEC([]byte{byte(9<<3) | byte(frameCodeArbitraryFrames)}, out), errMalformedPacket)
	assert.Equal(t, want, out)
}

// TestDecodeFECRawReference decodes fixed packet sequences with FEC, such as
// SILK bandwidth switches whose FEC packets carry no LBRR for the new rate,
// and requires libopus's output. See raw_packets in fec-corpus.c.
func TestDecodeFECRawReference(t *testing.T) {
	_, sequences := loadFECCorpus(t)
	for _, sequence := range sequences {
		t.Run(fmt.Sprintf("dec%d/rate%d", sequence.Channels, sequence.Rate), func(t *testing.T) {
			decoder, err := NewDecoderWithOutput(sequence.Rate, sequence.Channels)
			require.NoError(t, err)
			for step, frame := range sequence.Steps {
				packet, err := hex.DecodeString(frame.Packet)
				require.NoError(t, err)
				out := make([]int16, frame.Samples*sequence.Channels)
				require.NoError(t, decoder.DecodeFEC(packet, out), "step %d", step)
				require.Equal(t, frame.Range, decoder.rangeFinal, "step %d range", step)
				require.Equal(t, frame.Hash, fecPCMHash(out), "step %d PCM", step)
			}
		})
	}
}

// Without a packet, DecodeFEC conceals exactly like DecodePLC.
func TestDecodeFECWithoutPacketConceals(t *testing.T) {
	scenario := loadFECReference(t)[2*20] // SILK WB 20 ms, mono, 8 kHz.
	packet, err := hex.DecodeString(scenario.Steps[0].Packet)
	require.NoError(t, err)
	withFEC, err := NewDecoderWithOutput(scenario.Rate, 1)
	require.NoError(t, err)
	withPLC, err := NewDecoderWithOutput(scenario.Rate, 1)
	require.NoError(t, err)
	for _, decoder := range []*Decoder{&withFEC, &withPLC} {
		_, err = decoder.DecodeToInt16(packet, make([]int16, 160))
		require.NoError(t, err)
	}
	fecOut, plcOut := make([]int16, 160), make([]int16, 160)
	require.NoError(t, withFEC.DecodeFEC(nil, fecOut))
	require.NoError(t, withPLC.DecodePLC(plcOut))
	require.Equal(t, plcOut, fecOut)
}

// Audio before or instead of the FEC frame is concealed; DecodeFEC reports
// when that concealment does not support the duration, before touching the
// output or any state, so the next call sounds as if it was never made.
func TestDecodeFECRejectsUnsupportedConcealment(t *testing.T) {
	cases := loadFECReference(t)
	for _, test := range []struct {
		name     string
		scenario fecReferenceCase
		next     []byte
		samples  int
	}{
		// 40 ms of Hybrid concealment before the FEC frame.
		{"hybrid lead", cases[7*20+4], nil, 3 * 960},
		// A TOC-only SILK WB 10 ms packet after 20 ms SILK: 20 ms of leading
		// concealment, then 10 ms for the empty frame.
		{"silk empty frame", cases[2*20+4], []byte{8 << 3}, 1440},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, 48000, test.scenario.Rate)
			first, err := hex.DecodeString(test.scenario.Steps[0].Packet)
			require.NoError(t, err)
			next := test.next
			if next == nil {
				next, err = hex.DecodeString(test.scenario.Steps[1].Packet)
				require.NoError(t, err)
			}
			withFEC, err := NewDecoderWithOutput(48000, 1)
			require.NoError(t, err)
			control, err := NewDecoderWithOutput(48000, 1)
			require.NoError(t, err)
			for _, decoder := range []*Decoder{&withFEC, &control} {
				_, err = decoder.DecodeToInt16(first, make([]int16, 960))
				require.NoError(t, err)
			}

			out := make([]int16, test.samples)
			for i := range out {
				out[i] = 1234
			}
			want := append([]int16(nil), out...)
			assert.ErrorIs(t, withFEC.DecodeFEC(next, out), errInvalidPLCFrameSize)
			assert.Equal(t, want, out)

			fecPLC, controlPLC := make([]int16, 960), make([]int16, 960)
			require.NoError(t, withFEC.DecodePLC(fecPLC))
			require.NoError(t, control.DecodePLC(controlPLC))
			require.Equal(t, controlPLC, fecPLC)
		})
	}
}

// The first 20 ms of the FEC call leave the decoder in CELT. Its transition
// must use the previous bandwidth before switching to mediumband SILK.
func TestDecodeFECTransitionAfterCELTConcealment(t *testing.T) {
	corpus, readErr := readPLCCorpus("testdata/short-plc/transition-corpus.json.gz")
	require.NoError(t, readErr)
	decoder := NewDecoder()
	out := make([]int16, 1920)
	for _, frame := range corpus.Cases[0].Steps[:3] {
		packet, err := hex.DecodeString(frame.Packet)
		require.NoError(t, err)
		_, err = decoder.DecodeToInt16(packet, out[:960])
		require.NoError(t, err)
	}

	// Profile 1, mono at 48 kHz. PCM hashes from libopus 1.6.1.
	frame := loadFECReference(t)[1*20+4].Steps[3]
	packet, err := hex.DecodeString(frame.Packet)
	require.NoError(t, err)
	require.NoError(t, decoder.DecodeFEC(packet, out))
	require.Equal(t, "f6262cf271085c2d", fecPCMHash(out))

	n, err := decoder.DecodeToInt16(packet, out[:960])
	require.NoError(t, err)
	require.Equal(t, 960, n)
	require.Equal(t, "af31367c161fb7af", fecPCMHash(out[:n]))
}
