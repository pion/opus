// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package opus

import (
	"bytes"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"

	"github.com/pion/opus/pkg/oggreader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nolint: gochecknoglobals
var (
	testoggfile = flag.String("oggfile", "", "ogg file for benchmark")
	_testogg    struct {
		once sync.Once
		err  error
		data []byte
	}
)

func loadTestOgg(tb testing.TB) []byte {
	tb.Helper()

	if *testoggfile == "" {
		tb.Skip("-oggfile not specified")
	}

	_testogg.once.Do(func() {
		_testogg.data, _testogg.err = os.ReadFile(*testoggfile)
	})
	if _testogg.err != nil {
		tb.Fatal("unable to load -oggfile", _testogg.err)
	}

	return _testogg.data
}

func BenchmarkDecode(b *testing.B) {
	data := loadTestOgg(b)
	b.ResetTimer()
	for range b.N {
		benchmarkData(b, data)
	}
}

func benchmarkData(b *testing.B, data []byte) {
	b.Helper()

	var out [1920]byte
	ogg, _, err := oggreader.NewWith(bytes.NewReader(data))
	if err != nil {
		b.Fatal(err)
	}

	decoder := NewDecoder()
	for {
		segments, _, err := ogg.ParseNextPage()

		if errors.Is(err, io.EOF) {
			break
		} else if bytes.HasPrefix(segments[0], []byte("OpusTags")) {
			continue
		}

		if err != nil {
			b.Fatal(err)
		}

		for i := range segments {
			if _, _, err = decoder.Decode(segments[i], out[:]); err != nil {
				b.Fatal(err)
			}
		}
	}
}

//go:embed testdata/tiny.ogg
var tinyogg []byte // nolint: gochecknoglobals

func firstTinyOggPacket(t *testing.T) []byte {
	t.Helper()

	ogg, _, err := oggreader.NewWith(bytes.NewReader(tinyogg))
	require.NoError(t, err)
	for {
		segments, _, err := ogg.ParseNextPage()
		if errors.Is(err, io.EOF) {
			require.FailNow(t, "no Opus audio packet found")
		}
		require.NoError(t, err)
		if len(segments) == 0 || bytes.HasPrefix(segments[0], []byte("OpusTags")) {
			continue
		}

		return segments[0]
	}
}

func TestTinyOgg(t *testing.T) {
	var out [1920]byte

	ogg, _, err := oggreader.NewWith(bytes.NewReader(tinyogg))
	assert.NoError(t, err)

	decoder := NewDecoder()
	for {
		segments, _, err := ogg.ParseNextPage()
		if errors.Is(err, io.EOF) {
			break
		} else if bytes.HasPrefix(segments[0], []byte("OpusTags")) {
			continue
		}
		assert.NoError(t, err)

		for i := range segments {
			if _, _, err = decoder.Decode(segments[i], out[:]); err != nil {
				return
			}
		}
	}
}

func TestNewDecoderWithOutput(t *testing.T) {
	decoder, err := NewDecoderWithOutput(16000, 2)
	assert.NoError(t, err)
	assert.Equal(t, 16000, decoder.sampleRate)
	assert.Equal(t, 2, decoder.channels)

	_, err = NewDecoderWithOutput(44100, 1)
	assert.ErrorIs(t, err, errInvalidSampleRate)

	_, err = NewDecoderWithOutput(48000, 3)
	assert.ErrorIs(t, err, errInvalidChannelCount)
}

func TestInitResetsCeltState(t *testing.T) {
	decoder := NewDecoder()
	_, _, stereo, sampleCount, decodedChannelCount, err := decoder.decode(
		[]byte{byte(16<<3) | byte(frameCodeOneFrame), 0xff, 0xff},
		nil,
	)
	assert.NoError(t, err)
	assert.False(t, stereo)
	assert.Positive(t, sampleCount)
	assert.Equal(t, 1, decodedChannelCount)
	assert.NotZero(t, decoder.celtDecoder.FinalRange())

	decoder.celtBuffer = []float32{1}
	decoder.rangeFinal = 42

	err = decoder.Init(48000, 1)

	assert.NoError(t, err)
	assert.Zero(t, decoder.celtDecoder.FinalRange())
	assert.Empty(t, decoder.celtBuffer)
	assert.Zero(t, decoder.rangeFinal)
}

func TestDecodeToFloat32(t *testing.T) {
	decoder, err := NewDecoderWithOutput(16000, 2)
	assert.NoError(t, err)

	out := make([]float32, 320)
	sampleCount, err := decoder.DecodeToFloat32([]byte{byte(8<<3) | byte(frameCodeOneFrame)}, out)
	assert.NoError(t, err)
	assert.Equal(t, 160, sampleCount)

	_, err = decoder.DecodeToFloat32(
		[]byte{byte(12<<3) | 0b00000100 | byte(frameCodeOneFrame)},
		out[:319],
	)
	assert.ErrorIs(t, err, errOutBufferTooSmall)
	assert.Equal(t, BandwidthSuperwideband, decoder.lastPacketBandwidth)
	assert.True(t, decoder.lastPacketIsStereo)
}

func TestFinishDecodeToFloat32ClearsSilkRedundancyOnError(t *testing.T) {
	decoder := NewDecoder()
	decoder.silkRedundancyFades = append(decoder.silkRedundancyFades, silkRedundancyFade{})
	decoder.silkCeltAdditions = append(decoder.silkCeltAdditions, silkCeltAddition{})

	_, err := decoder.finishDecodeToFloat32(nil, BandwidthWideband, 16000, 160, 1)

	assert.ErrorIs(t, err, errOutBufferTooSmall)
	assert.Empty(t, decoder.silkRedundancyFades)
	assert.Empty(t, decoder.silkCeltAdditions)
}

func TestDecodeCeltAtBandwidthSampleRateSkipsSilkResampler(t *testing.T) {
	decoder, err := NewDecoderWithOutput(8000, 1)
	assert.NoError(t, err)
	out := make([]float32, 20)

	sampleCount, err := decoder.DecodeToFloat32([]byte{byte(16<<3) | byte(frameCodeOneFrame)}, out)

	assert.NoError(t, err)
	assert.Equal(t, 20, sampleCount)
	assert.Zero(t, decoder.silkResamplerBandwidth)
}

func TestDecodeHybridAtBandwidthSampleRateSkipsSilkResampler(t *testing.T) {
	decoder, err := NewDecoderWithOutput(24000, 1)
	assert.NoError(t, err)
	out := make([]float32, 240)

	sampleCount, err := decoder.DecodeToFloat32([]byte{byte(12<<3) | byte(frameCodeOneFrame)}, out)

	assert.NoError(t, err)
	assert.Equal(t, 240, sampleCount)
	assert.Zero(t, decoder.silkResamplerBandwidth)
}

func TestDecodeToInt16(t *testing.T) {
	decoder, err := NewDecoderWithOutput(8000, 1)
	assert.NoError(t, err)

	out := make([]int16, 80)
	sampleCount, err := decoder.DecodeToInt16([]byte{byte(0<<3) | byte(frameCodeOneFrame)}, out)
	assert.NoError(t, err)
	assert.Equal(t, 80, sampleCount)
}

func TestDecodePLC(t *testing.T) {
	packet := firstTinyOggPacket(t)

	for _, channels := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d_channel", channels), func(t *testing.T) {
			decoder, err := NewDecoderWithOutput(24000, channels)
			require.NoError(t, err)

			decoded := make([]int16, 5760*channels)
			_, err = decoder.DecodeToInt16(packet, decoded)
			require.NoError(t, err)

			plc := make([]int16, 480*channels)
			require.NoError(t, decoder.DecodePLC(plc))
			assert.NotEqual(t, make([]int16, len(plc)), plc)

			require.NoError(t, decoder.DecodePLC(plc))
		})
	}
}

func TestDecodePLCFrameSizeValidation(t *testing.T) {
	decoder, err := NewDecoderWithOutput(24000, 1)
	require.NoError(t, err)

	err = decoder.DecodePLC(nil)
	assert.ErrorIs(t, err, errInvalidPLCFrameSize)

	err = decoder.DecodePLC(make([]int16, 479))
	assert.ErrorIs(t, err, errInvalidPLCFrameSize)

	err = decoder.DecodePLC(make([]int16, 481))
	assert.ErrorIs(t, err, errInvalidPLCFrameSize)

	err = decoder.DecodePLC(make([]int16, 960))
	assert.ErrorIs(t, err, errInvalidPLCFrameSize)
}

func TestDecodePLCConcealsOneAtomicLongSILKPacket(t *testing.T) {
	const sampleRate = 16000

	for _, duration := range []int{2, 3} {
		t.Run(fmt.Sprintf("%dms", duration*20), func(t *testing.T) {
			encoder, err := NewEncoder()
			require.NoError(t, err)

			input := make([]int16, duration*sampleRate/50)
			for i := range input {
				input[i] = int16((i%80)*400 - 16000)
			}
			packet := make([]byte, maxOpusFrameSize)
			written, err := encoder.EncodeSILK(input, BandwidthWideband, packet)
			require.NoError(t, err)

			decoder, err := NewDecoderWithOutput(sampleRate, 1)
			require.NoError(t, err)
			decoded := make([]int16, len(input))
			samples, err := decoder.DecodeToInt16(packet[:written], decoded)
			require.NoError(t, err)
			require.Equal(t, len(input), samples)

			plc := make([]int16, len(input))
			require.NoError(t, decoder.DecodePLC(plc))
			assert.NotEqual(t, make([]int16, len(plc)), plc)

			decoded = make([]int16, len(input))
			samples, err = decoder.DecodeToInt16(packet[:written], decoded)
			require.NoError(t, err)
			require.Equal(t, len(input), samples)
		})
	}
}

func TestDecodePLCRejectsLongOutputForNonSILKModes(t *testing.T) {
	for _, test := range []struct {
		name       string
		mode       configurationMode
		redundancy bool
	}{
		{name: "Hybrid", mode: configurationModeHybrid},
		{name: "CELT", mode: configurationModeCELTOnly},
		{name: "SILK redundancy", mode: configurationModeSilkOnly, redundancy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			decoder, err := NewDecoderWithOutput(16000, 1)
			require.NoError(t, err)
			decoder.previousMode = test.mode
			decoder.previousRedundancy = test.redundancy

			err = decoder.DecodePLC(make([]int16, 960))
			assert.ErrorIs(t, err, errInvalidPLCFrameSize)
		})
	}
}

func TestDecodePLCStateValidation(t *testing.T) {
	var uninitialized Decoder
	assert.ErrorIs(t, uninitialized.DecodePLC(nil), errInvalidSampleRate)

	decoder := NewDecoder()
	decoder.channels = 0
	assert.ErrorIs(t, decoder.DecodePLC(nil), errInvalidChannelCount)
}

func TestDecodePLCWithoutPreviousPacket(t *testing.T) {
	decoder := NewDecoder()
	out := make([]int16, decoder.sampleRate/50*decoder.channels)

	require.NoError(t, decoder.DecodePLC(out))
	assert.Equal(t, make([]int16, len(out)), out)
}

func TestDecodePLCUnsupportedMode(t *testing.T) {
	decoder := NewDecoder()
	decoder.previousMode = configurationMode(255)

	err := decoder.DecodePLC(make([]int16, decoder.sampleRate/50*decoder.channels))
	assert.ErrorIs(t, err, errUnsupportedConfigurationMode)
}

func TestDecodePLCUsesCELTForRedundancy(t *testing.T) {
	decoder := NewDecoder()
	decoder.previousMode = configurationModeSilkOnly
	decoder.previousRedundancy = true
	decoder.lastPacketBandwidth = BandwidthWideband

	require.NoError(t, decoder.DecodePLC(make([]int16, decoder.sampleRate/50*decoder.channels)))
}

func TestDecodePLCFrameErrors(t *testing.T) {
	decoder := NewDecoder()
	out := make([]float32, decoder.sampleRate/50*decoder.channels)
	decoder.lastPacketBandwidth = Bandwidth(255)

	assert.Error(t, decoder.decodeCeltPLCFrame(out, decoder.sampleRate/50, false))
	assert.Error(t, decoder.decodeHybridPLCFrame(out, decoder.sampleRate/50))
	assert.Error(t, decoder.decodeSilkPLCFrame(out, 0, BandwidthWideband, false))
	assert.Error(t, decoder.decodeSilkPLCFrame(out, decoder.sampleRate/50, Bandwidth(255), false))
}

func TestCopyChannels(t *testing.T) {
	for _, test := range []struct {
		name           string
		in             []float32
		inputChannels  int
		outputChannels int
		expected       []float32
	}{
		{name: "same", in: []float32{0.25, 0.5}, inputChannels: 2, outputChannels: 2, expected: []float32{0.25, 0.5}},
		{name: "mono to stereo", in: []float32{0.25}, inputChannels: 1, outputChannels: 2, expected: []float32{0.25, 0.25}},
		{name: "stereo to mono", in: []float32{0.25, 0.75}, inputChannels: 2, outputChannels: 1, expected: []float32{0.5}},
	} {
		t.Run(test.name, func(t *testing.T) {
			out := make([]float32, len(test.expected))
			copyChannels(out, test.in, test.inputChannels, test.outputChannels, 1)
			assert.Equal(t, test.expected, out)
		})
	}
}

func TestDecodePLCModes(t *testing.T) {
	for _, test := range []struct {
		name          string
		configuration configuration
		frameSamples  int
	}{
		{name: "SILK", configuration: 8, frameSamples: 480},
		{name: "Hybrid", configuration: 12, frameSamples: 480},
		{name: "CELT", configuration: 16, frameSamples: 120},
	} {
		t.Run(test.name, func(t *testing.T) {
			decoder := NewDecoder()
			packet := []byte{byte(test.configuration << 3)}
			_, err := decoder.DecodeToFloat32(packet, make([]float32, test.frameSamples))
			require.NoError(t, err)

			require.NoError(t, decoder.DecodePLC(make([]int16, 960)))
		})
	}
}

func TestDecodeSilkFrameDurations(t *testing.T) {
	for _, test := range []struct {
		name          string
		configuration configuration
		sampleCount   int
	}{
		{name: "10ms", configuration: 8, sampleCount: 160},
		{name: "20ms", configuration: 9, sampleCount: 320},
		{name: "40ms", configuration: 10, sampleCount: 640},
		{name: "60ms", configuration: 11, sampleCount: 960},
	} {
		t.Run(test.name, func(t *testing.T) {
			decoder := NewDecoder()
			_, _, _, _, _, err := decoder.decode([]byte{byte(test.configuration<<3) | byte(frameCodeOneFrame)}, nil)
			assert.NoError(t, err)
			assert.Len(t, decoder.silkBuffer, test.sampleCount)
		})
	}
}

func TestSilkFrameSampleCount(t *testing.T) {
	assert.Equal(t, 80, configuration(0).silkFrameSampleCount())
	assert.Equal(t, 120, configuration(4).silkFrameSampleCount())
	assert.Equal(t, 160, configuration(8).silkFrameSampleCount())
	assert.Equal(t, 0, configuration(12).silkFrameSampleCount())
	assert.Equal(t, 0, configuration(16).silkFrameSampleCount())
}

func TestCeltFrameSampleCount(t *testing.T) {
	assert.Equal(t, 120, configuration(16).celtFrameSampleCount())
	assert.Equal(t, 240, configuration(17).celtFrameSampleCount())
	assert.Equal(t, 480, configuration(18).celtFrameSampleCount())
	assert.Equal(t, 960, configuration(19).celtFrameSampleCount())
	assert.Equal(t, 960, configuration(31).celtFrameSampleCount())
	assert.Equal(t, 0, configuration(0).celtFrameSampleCount())
	assert.Equal(t, 0, configuration(12).celtFrameSampleCount())
}

func TestDecodedSampleRate(t *testing.T) {
	assert.Equal(t, 8000, configuration(0).decodedSampleRate())
	assert.Equal(t, 16000, configuration(8).decodedSampleRate())
	assert.Equal(t, celtSampleRate, configuration(16).decodedSampleRate())
	assert.Equal(t, celtSampleRate, configuration(31).decodedSampleRate())
	assert.Equal(t, celtSampleRate, configuration(12).decodedSampleRate())
}

func TestDecodeCeltOnly(t *testing.T) {
	decoder := NewDecoder()

	bandwidth, _, isStereo, sampleCount, _, err := decoder.decode([]byte{byte(16<<3) | byte(frameCodeOneFrame)}, nil)

	assert.NoError(t, err)
	assert.Equal(t, BandwidthNarrowband, bandwidth)
	assert.False(t, isStereo)
	assert.Equal(t, 120, sampleCount)
	assert.Zero(t, decoder.rangeFinal)
	assert.Equal(t, configurationModeCELTOnly, decoder.previousMode)
}

func TestDecodeHybrid(t *testing.T) {
	decoder := NewDecoder()

	bandwidth, _, isStereo, sampleCount, _, err := decoder.decode([]byte{byte(12<<3) | byte(frameCodeOneFrame)}, nil)

	assert.NoError(t, err)
	assert.Equal(t, BandwidthSuperwideband, bandwidth)
	assert.False(t, isStereo)
	assert.Equal(t, 480, sampleCount)
	assert.Equal(t, configurationModeHybrid, decoder.previousMode)
}

func TestResetModeStateCopiesSilkResamplerAcrossHybridTransitions(t *testing.T) {
	decoder := NewDecoder()
	assert.NoError(t, decoder.silkResampler[0].Init(BandwidthWideband.SampleRate(), celtSampleRate))
	decoder.silkResamplerBandwidth = BandwidthWideband
	decoder.silkResamplerChannels = 1
	decoder.previousMode = configurationModeSilkOnly

	decoder.resetModeState(configurationModeHybrid)

	assert.Equal(t, 1, decoder.hybridSilkChannels)

	decoder.previousMode = configurationModeHybrid
	decoder.silkResamplerBandwidth = 0
	decoder.silkResamplerChannels = 0

	decoder.resetModeState(configurationModeSilkOnly)

	assert.Equal(t, BandwidthWideband, decoder.silkResamplerBandwidth)
	assert.Equal(t, 1, decoder.silkResamplerChannels)
}

func TestDecodeHybridRedundancyHeader(t *testing.T) {
	// These deterministic payloads drive the RFC 6716 Section 4.5.1 Hybrid
	// redundancy parser through both valid transition directions.
	for _, test := range []struct {
		name       string
		frame      []byte
		celtToSilk bool
		celtData   int
	}{
		{
			name: "silk to celt",
			frame: []byte{
				255, 240, 20, 244, 193, 153, 114, 153, 174, 176, 113, 79, 114, 176, 30, 111,
				78, 251, 135, 241, 38, 152, 99, 238, 115, 216, 157, 159, 172, 149, 251, 21,
			},
			celtToSilk: false,
			celtData:   28,
		},
		{
			name: "celt to silk",
			frame: []byte{
				255, 248, 200, 183, 233, 107, 204, 67, 193, 228, 222, 25, 186, 202, 13, 26,
				79, 90, 131, 149, 102, 178, 120, 213, 146, 125, 92, 227, 83, 96, 134, 146,
			},
			celtToSilk: true,
			celtData:   5,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			decoder := NewDecoder()
			decoder.rangeDecoder.Init(test.frame)

			redundancy := decoder.decodeHybridRedundancyHeader(test.frame)

			assert.True(t, redundancy.present)
			assert.Equal(t, test.celtToSilk, redundancy.celtToSilk)
			assert.Equal(t, test.celtData, redundancy.celtDataLen)
			assert.Equal(t, test.frame[test.celtData:], redundancy.data)
		})
	}
}

func TestDecodeSilkOnlyRedundancyHeader(t *testing.T) {
	decoder := NewDecoder()
	frame := make([]byte, 32)
	// Start after the SILK payload so the remaining bytes become redundant CELT
	// data, as described by RFC 6716 Section 4.5.1.2.
	decoder.rangeDecoder.SetInternalValues(frame, 32, 1<<30, 0)

	redundancy, err := decoder.decodeSilkOnlyRedundancyHeader(frame, BandwidthMediumband)

	assert.NoError(t, err)
	assert.True(t, redundancy.present)
	assert.True(t, redundancy.celtToSilk)
	assert.Equal(t, 1, redundancy.celtDataLen)
	assert.Equal(t, frame[1:], redundancy.data)

	_, expectedEndBand, err := decoder.celtDecoder.Mode().BandRangeForSampleRate(BandwidthWideband.SampleRate())
	assert.NoError(t, err)
	assert.Equal(t, expectedEndBand, redundancy.endBand)
}

func TestDecodeHybridRedundantFrame(t *testing.T) {
	decoder := NewDecoder()
	redundancy := hybridRedundancy{data: []byte{0xff, 0xff}}
	endBand, err := decoder.celtEndBandForSilkBandwidth(BandwidthWideband)
	assert.NoError(t, err)

	err = decoder.decodeHybridRedundantFrame(&redundancy, false, 1, endBand)

	assert.NoError(t, err)
	assert.Len(t, redundancy.audio, hybridRedundantFrameSampleCount)
	assert.NotZero(t, redundancy.rng)
}

func TestAddHybridSilkMapsChannels(t *testing.T) {
	for _, test := range []struct {
		name               string
		streamChannelCount int
		outputChannelCount int
		silkPCM            []float32
		expected           []float32
	}{
		{
			name:               "mono",
			streamChannelCount: 1,
			outputChannelCount: 1,
			silkPCM:            []float32{0.25},
			expected:           []float32{0.25},
		},
		{
			name:               "mono to stereo",
			streamChannelCount: 1,
			outputChannelCount: 2,
			silkPCM:            []float32{0.25},
			expected:           []float32{0.25, 0.25},
		},
		{
			name:               "stereo to mono",
			streamChannelCount: 2,
			outputChannelCount: 1,
			silkPCM:            []float32{0.25, 0.5},
			expected:           []float32{0.375},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			decoder := NewDecoder()
			out := make([]float32, len(test.expected))

			decoder.addHybridSilk(out, test.silkPCM, test.streamChannelCount, test.outputChannelCount, 1)

			assert.Equal(t, test.expected, out)
		})
	}
}

func TestDecodeSilkFramesAddsHybridTransitionAudio(t *testing.T) {
	decoder := NewDecoder()
	decoder.previousMode = configurationModeHybrid

	bandwidth, _, isStereo, sampleCount, decodedChannelCount, err := decoder.decodeSilkFrames(
		configuration(8),
		tableOfContentsHeader(byte(8<<3)|byte(frameCodeOneFrame)),
		[][]byte{nil},
		nil,
		false,
	)

	assert.NoError(t, err)
	assert.Equal(t, BandwidthWideband, bandwidth)
	assert.False(t, isStereo)
	assert.Equal(t, 160, sampleCount)
	assert.Equal(t, 1, decodedChannelCount)
	assert.Len(t, decoder.silkCeltAdditions, 1)
	assert.Len(t, decoder.silkCeltAdditions[0].audio, hybridFadeSampleCount)
}

func TestApplySilkTransitions(t *testing.T) {
	decoder := NewDecoder()
	decoder.resampleBuffer = make([]float32, 600)
	for i := range decoder.resampleBuffer {
		decoder.resampleBuffer[i] = 0.25
	}

	leadingAudio := make([]float32, 2*hybridFadeSampleCount)
	trailingAudio := make([]float32, 2*hybridFadeSampleCount)
	for i := range leadingAudio {
		leadingAudio[i] = 0.5
		trailingAudio[i] = 0.75
	}
	decoder.silkCeltAdditions = append(decoder.silkCeltAdditions, silkCeltAddition{
		audio:        []float32{0.125},
		startSample:  0,
		channelCount: 1,
	})
	decoder.silkRedundancyFades = append(
		decoder.silkRedundancyFades,
		silkRedundancyFade{
			celtToSilk:       true,
			audio:            leadingAudio,
			startSample:      1,
			frameSampleCount: 2 * hybridFadeSampleCount,
			channelCount:     1,
		},
		silkRedundancyFade{
			audio:            trailingAudio,
			startSample:      2 * hybridFadeSampleCount,
			frameSampleCount: 2 * hybridFadeSampleCount,
			channelCount:     1,
		},
	)

	decoder.applySilkTransitions(decoder.resampleBuffer, 1)
	decoder.clearSilkRedundancyTransitions()

	assert.Equal(t, float32(0.375), decoder.resampleBuffer[0])
	assert.Equal(t, float32(0.5), decoder.resampleBuffer[1])
	assert.NotEqual(t, float32(0.25), decoder.resampleBuffer[1+hybridFadeSampleCount])
	assert.NotEqual(t, float32(0.25), decoder.resampleBuffer[3*hybridFadeSampleCount+60])
	assert.Empty(t, decoder.silkCeltAdditions)
	assert.Empty(t, decoder.silkRedundancyFades)
}
