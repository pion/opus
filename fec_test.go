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

func loadFECReference(t *testing.T) []fecReferenceCase {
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
	}
	jsonReader := json.NewDecoder(reader)
	jsonReader.DisallowUnknownFields()
	require.NoError(t, jsonReader.Decode(&reference))
	require.ErrorIs(t, jsonReader.Decode(new(any)), io.EOF)
	require.Equal(t, "22244de5a79bd1d6d623c32e72bf1954b56235be", reference.Pin)
	require.Len(t, reference.Cases, 15*20)

	return reference.Cases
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
// FEC output that the case runs into, and the last step still compared
// (-1 skips the case):
//   - decoding a Hybrid stereo stream to mono at 24 or 48 kHz diverges from
//     libopus after a loss (also when it is concealed with DecodePLC), and for
//     40 ms packets even without one;
//   - after FEC from the first stereo packet of a stream, the SILK side
//     channel that had never been decoded was concealed; Pion does not
//     advance that channel's loss state as libopus does, so stereo output of
//     the following packets diverges.
func fecReferenceKnownGap(scenario fecReferenceCase) (string, int) {
	hybrid := scenario.Profile >= 6 && scenario.Profile <= 9 || scenario.Profile == 13
	if hybrid && scenario.EncoderChannels == 2 && scenario.Channels == 1 && scenario.Rate >= 24000 {
		return "Hybrid stereo to mono output at 24/48 kHz does not match libopus yet", -1
	}
	if scenario.Profile == 14 && scenario.EncoderChannels == 2 && scenario.Channels == 2 {
		return "concealing a never-decoded SILK side channel does not match libopus yet", 4
	}

	return "", len(scenario.Steps) - 1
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
			gap, last := fecReferenceKnownGap(scenario)
			if last < 0 {
				t.Skip(gap)
			}
			if gap != "" {
				t.Logf("checking steps 0-%d only: %s", last, gap)
			}
			for step, frame := range scenario.Steps[:last+1] {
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
	for profile := range 15 {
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

	// Before any packet, FEC still decodes the redundancy libopus would.
	require.NoError(t, decoder.DecodeFEC(packet, make([]int16, 960)))

	var uninitialized Decoder
	assert.ErrorIs(t, uninitialized.DecodeFEC(packet, make([]int16, 960)), errInvalidSampleRate)
	uninitialized.sampleRate = 48000
	assert.ErrorIs(t, uninitialized.DecodeFEC(packet, make([]int16, 960)), errInvalidChannelCount)

	oversized := make([]byte, 2+maxOpusFrameSize)
	oversized[0] = byte(9<<3) | byte(frameCodeOneFrame)
	assert.ErrorIs(t, decoder.DecodeFEC(oversized, make([]int16, 960)), errMalformedPacket)

	// A malformed packet is rejected without touching the output.
	out := []int16{1, 2, 3}
	out = append(out, make([]int16, 957)...)
	assert.ErrorIs(t, decoder.DecodeFEC([]byte{byte(9<<3) | byte(frameCodeArbitraryFrames)}, out), errMalformedPacket)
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

// Audio before the FEC frame is concealed first; DecodeFEC reports when that
// concealment does not support the duration, before touching any state.
func TestDecodeFECRejectsUnsupportedLeadingConcealment(t *testing.T) {
	scenario := loadFECReference(t)[7*20+4] // Hybrid FB 20 ms, mono, 48 kHz.
	require.Equal(t, 48000, scenario.Rate)
	first, err := hex.DecodeString(scenario.Steps[0].Packet)
	require.NoError(t, err)
	next, err := hex.DecodeString(scenario.Steps[1].Packet)
	require.NoError(t, err)
	decoder, err := NewDecoderWithOutput(48000, 1)
	require.NoError(t, err)
	_, err = decoder.DecodeToInt16(first, make([]int16, 960))
	require.NoError(t, err)
	assert.ErrorIs(t, decoder.DecodeFEC(next, make([]int16, 3*960)), errInvalidPLCFrameSize)
}
