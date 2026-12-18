// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// Package opus provides a Opus Audio Codec RFC 6716 implementation
package opus

import (
	"fmt"
	"math"
	"slices"

	"github.com/pion/opus/internal/celt"
	"github.com/pion/opus/internal/rangecoding"
	silkresample "github.com/pion/opus/internal/resample/silk"
	"github.com/pion/opus/internal/silk"
)

const (
	maxOpusFrameSize                = 1275
	maxOpusFramesPerPacket          = 48
	maxOpusPacketDurationNanosecond = 120000000
	maxSilkFrameSampleCount         = 320
	maxCeltFrameSampleCount         = 960
	celtSampleRate                  = 48000
	hybridRedundantFrameSampleCount = celtSampleRate / 200
	hybridFadeSampleCount           = celtSampleRate / 400
)

// Decoder decodes the Opus bitstream into PCM.
type Decoder struct {
	silkDecoder            silk.Decoder
	silkBuffer             []float32
	celtDecoder            celt.Decoder
	celtBuffer             []float32
	rangeDecoder           rangecoding.Decoder
	rangeFinal             uint32
	previousMode           configurationMode
	previousRedundancy     bool
	resampleBuffer         []float32
	resampleChannelIn      [2][]float32
	resampleChannelOut     [2][]float32
	silkResampler          [2]silkresample.Resampler
	silkResamplerBandwidth Bandwidth
	silkResamplerChannels  int
	silkStreamChannels     int
	hybridSilkResampler    [2]silkresample.Resampler
	hybridSilkChannels     int
	hybridSilkBuffer       []float32
	hybridSilkPCM          []float32
	hybridSilkTransition   []float32
	silkRedundancyFades    []silkRedundancyFade
	silkCeltAdditions      []silkCeltAddition
	floatBuffer            []float32
	softClipMem            softClipMemory
	plcBuffer              []float32
	plcOutputBuffer        []float32
	sampleRate             int
	channels               int
	lastPacketBandwidth    Bandwidth
	lastPacketIsStereo     bool
	lastPacketFrameSamples int
	lastPacketMode         configurationMode
	packetFrames           [maxOpusFramesPerPacket][]byte
}

type silkRedundancyFade struct {
	celtToSilk       bool
	audio            []float32
	startSample      int
	frameSampleCount int
	channelCount     int
}

type silkCeltAddition struct {
	audio        []float32
	startSample  int
	channelCount int
}

// NewDecoder creates a new Opus Decoder.
func NewDecoder() Decoder {
	decoder, _ := NewDecoderWithOutput(BandwidthFullband.SampleRate(), 1)

	return decoder
}

// NewDecoderWithOutput creates a new Opus Decoder with the requested output sample rate and channel count.
func NewDecoderWithOutput(sampleRate, channels int) (Decoder, error) {
	decoder := Decoder{
		silkDecoder: silk.NewDecoder(),
		silkBuffer:  make([]float32, maxSilkFrameSampleCount),
		celtDecoder: celt.NewDecoder(),
	}
	if err := decoder.Init(sampleRate, channels); err != nil {
		return Decoder{}, err
	}

	return decoder, nil
}

// Init initializes a pre-allocated Opus decoder.
func (d *Decoder) Init(sampleRate, channels int) error {
	switch sampleRate {
	case 8000, 12000, 16000, 24000, 48000:
	default:
		return errInvalidSampleRate
	}
	switch channels {
	case 1, 2:
	default:
		return errInvalidChannelCount
	}

	d.sampleRate = sampleRate
	d.channels = channels
	d.silkDecoder = silk.NewDecoder()
	d.celtDecoder.Reset()
	d.celtBuffer = d.celtBuffer[:0]
	d.rangeDecoder = rangecoding.Decoder{}
	d.silkResampler = [2]silkresample.Resampler{}
	d.silkResamplerBandwidth = 0
	d.silkResamplerChannels = 0
	d.silkStreamChannels = 0
	d.softClipMem = softClipMemory{}
	d.hybridSilkResampler = [2]silkresample.Resampler{}
	d.hybridSilkChannels = 0
	d.clearSilkRedundancyTransitions()
	d.rangeFinal = 0
	d.previousMode = 0
	d.previousRedundancy = false
	d.lastPacketBandwidth = 0
	d.lastPacketIsStereo = false
	d.lastPacketFrameSamples = 0
	d.lastPacketMode = 0

	return nil
}

// resampleSilk uses the RFC 6716 C reference's decoder-side SILK resampler.
func (d *Decoder) resampleSilk(in, out []float32, channelCount int, bandwidth Bandwidth) error {
	if err := d.initSilkResampler(channelCount, bandwidth); err != nil {
		return err
	}

	samplesPerChannel := len(in) / channelCount
	resampledSamplesPerChannel := samplesPerChannel * d.sampleRate / bandwidth.SampleRate()
	for channelIndex := range channelCount {
		if err := d.resampleSilkChannel(
			in,
			out,
			channelIndex,
			channelCount,
			samplesPerChannel,
			resampledSamplesPerChannel,
		); err != nil {
			return err
		}
	}

	return nil
}

func (d *Decoder) initSilkResampler(channelCount int, bandwidth Bandwidth) error {
	if d.silkResamplerBandwidth != bandwidth {
		for i := range d.silkResampler {
			if err := d.silkResampler[i].Init(bandwidth.SampleRate(), d.sampleRate); err != nil {
				return err
			}
		}
		d.silkResamplerBandwidth = bandwidth
		d.silkResamplerChannels = channelCount
	}
	if channelCount == 2 && d.silkResamplerChannels == 1 {
		d.silkResampler[1].CopyStateFrom(&d.silkResampler[0])
	}
	d.silkResamplerChannels = channelCount

	return nil
}

func (d *Decoder) resampleSilkChannel(
	in, out []float32,
	channelIndex, channelCount, samplesPerChannel, resampledSamplesPerChannel int,
) error {
	if channelCount == 1 {
		// Mono samples are already contiguous, so skip deinterleave/reinterleave scratch.
		return d.silkResampler[channelIndex].Resample(
			in[:samplesPerChannel],
			out[:resampledSamplesPerChannel],
		)
	}

	if cap(d.resampleChannelIn[channelIndex]) < samplesPerChannel {
		d.resampleChannelIn[channelIndex] = make([]float32, samplesPerChannel)
	}
	if cap(d.resampleChannelOut[channelIndex]) < resampledSamplesPerChannel {
		d.resampleChannelOut[channelIndex] = make([]float32, resampledSamplesPerChannel)
	}
	channelIn := d.resampleChannelIn[channelIndex][:samplesPerChannel]
	channelOut := d.resampleChannelOut[channelIndex][:resampledSamplesPerChannel]
	for i := range samplesPerChannel {
		channelIn[i] = in[(i*channelCount)+channelIndex]
	}
	if err := d.silkResampler[channelIndex].Resample(channelIn, channelOut); err != nil {
		return err
	}
	for i := range resampledSamplesPerChannel {
		out[(i*channelCount)+channelIndex] = channelOut[i]
	}

	return nil
}

// resetModeState applies the decoder resets required by RFC 6716 Section 4.5.2
// before the first frame decoded in a new operating mode.
func (d *Decoder) resetModeState(mode configurationMode) {
	if d.previousMode == mode {
		return
	}

	switch mode {
	case configurationModeSilkOnly:
		if d.previousMode == configurationModeCELTOnly {
			d.silkDecoder = silk.NewDecoder()
			d.silkResamplerBandwidth = 0
			d.silkResamplerChannels = 0
		}
		if d.previousMode == configurationModeHybrid {
			d.copyHybridSilkResamplerToSilk()
		}
	case configurationModeCELTOnly:
		if !d.previousRedundancy {
			d.celtDecoder.Reset()
			clear(d.celtBuffer)
		}
	case configurationModeHybrid:
		if d.previousMode == configurationModeCELTOnly {
			d.silkDecoder = silk.NewDecoder()
			d.hybridSilkResampler = [2]silkresample.Resampler{}
			d.hybridSilkChannels = 0
		}
		if d.previousMode == configurationModeSilkOnly {
			d.copySilkResamplerToHybrid()
		}
	}
}

// copySilkResamplerToHybrid preserves the WB SILK resampler history across the
// normatively continuous WB SILK -> Hybrid transition in RFC 6716 Section 4.5.
func (d *Decoder) copySilkResamplerToHybrid() {
	if d.silkResamplerBandwidth != BandwidthWideband || d.silkResamplerChannels == 0 {
		// Nothing to carry over, so the next Hybrid frame starts a fresh resampler.
		d.hybridSilkChannels = 0

		return
	}
	for i := range d.hybridSilkResampler {
		d.hybridSilkResampler[i].CopyStateFrom(&d.silkResampler[i])
	}
	d.hybridSilkChannels = d.silkResamplerChannels
}

// copyHybridSilkResamplerToSilk preserves the same WB SILK history for the
// reverse Hybrid -> WB SILK transition described by RFC 6716 Section 4.5.
func (d *Decoder) copyHybridSilkResamplerToSilk() {
	if d.hybridSilkChannels == 0 {
		return
	}
	for i := range d.silkResampler {
		d.silkResampler[i].CopyStateFrom(&d.hybridSilkResampler[i])
	}
	d.silkResamplerBandwidth = BandwidthWideband
	d.silkResamplerChannels = d.hybridSilkChannels
}

func (c configuration) silkFrameSampleCount() int {
	if c.mode() != configurationModeSilkOnly {
		return 0
	}

	switch c.bandwidth() {
	case BandwidthNarrowband:
		return 8 * c.frameDuration().nanoseconds() / 1000000
	case BandwidthMediumband:
		return 12 * c.frameDuration().nanoseconds() / 1000000
	case BandwidthWideband:
		return 16 * c.frameDuration().nanoseconds() / 1000000
	case BandwidthSuperwideband, BandwidthFullband:
		return 0
	case BandwidthAuto:
		return 0
	}

	return 0
}

func (c configuration) celtFrameSampleCount() int {
	if c.mode() != configurationModeCELTOnly {
		return 0
	}
	if c.frameDuration() == frameDuration20ms {
		return maxCeltFrameSampleCount
	}

	return int(int64(c.frameDuration().nanoseconds()) * int64(celtSampleRate) / 1000000000)
}

func (c configuration) hybridFrameSampleCount() int {
	if c.mode() != configurationModeHybrid {
		return 0
	}

	return int(int64(c.frameDuration().nanoseconds()) * int64(celtSampleRate) / 1000000000)
}

func (c configuration) decodedSampleRate() int {
	switch c.mode() {
	case configurationModeSilkOnly:
		return c.bandwidth().SampleRate()
	case configurationModeCELTOnly, configurationModeHybrid:
		return celtSampleRate
	default:
		return 0
	}
}

// sampleCountAtRate converts a 48 kHz CELT-domain length into the caller's
// requested Opus API output rate.
func sampleCountAtRate(samples48 int, outputSampleRate int) int {
	return samples48 * outputSampleRate / celtSampleRate
}

// celtFadeSampleCount returns the 2.5 ms CELT transition overlap at the
// caller's output rate.
func celtFadeSampleCount(outputSampleRate int) int {
	return outputSampleRate / 400
}

// celtRedundantFrameSampleCount returns the 5 ms redundant CELT frame length
// at the caller's output rate.
func celtRedundantFrameSampleCount(outputSampleRate int) int {
	return outputSampleRate / 200
}

// applyModeTransition blends 2.5 or 5 ms of redundancy or PLC into the new frame.
func (d *Decoder) applyModeTransition(out, transition []float32, channelCount int) {
	fadeSamples := celtFadeSampleCount(d.sampleRate)
	fadeLen := fadeSamples * channelCount
	if len(transition) == 2*fadeLen {
		copy(out[:fadeLen], transition[:fadeLen])
		out = out[fadeLen:]
		transition = transition[fadeLen:]
	}
	celt.SmoothFadeWithSampleRate(transition, out, out, fadeSamples, channelCount, d.sampleRate)
}

func parseFrameLength(in []byte) (frameLength int, bytesRead int, err error) {
	if len(in) < 1 {
		return 0, 0, fmt.Errorf("%w: missing frame length", errMalformedPacket)
	}

	if in[0] < 252 {
		return int(in[0]), 1, nil
	}

	if len(in) < 2 {
		return 0, 0, fmt.Errorf("%w: truncated two-byte frame length", errMalformedPacket)
	}

	return int(in[0]) + 4*int(in[1]), 2, nil
}

func parsePacketFramesCode0(in []byte, frames [][]byte) ([][]byte, error) {
	// [R2] Code 0 uses an implicit frame length for the whole payload, so it
	// must not exceed the 1275-byte maximum.
	if len(in[1:]) > maxOpusFrameSize {
		return nil, fmt.Errorf("%w: frame size %d exceeds %d", errMalformedPacket, len(in[1:]), maxOpusFrameSize)
	}

	return append(frames, in[1:]), nil
}

func parsePacketFramesCode1(in []byte, frames [][]byte) ([][]byte, error) {
	payload := in[1:]
	// [R3] Code 1 packets have an odd total length so (N-1)/2 is integral.
	if len(payload)%2 != 0 {
		return nil, fmt.Errorf("%w: code 1 packet payload must be even-sized", errMalformedPacket)
	}

	// [R2] Code 1 uses an implicit length for both equal-sized frames.
	frameSize := len(payload) / 2
	if frameSize > maxOpusFrameSize {
		return nil, fmt.Errorf("%w: frame size %d exceeds %d", errMalformedPacket, frameSize, maxOpusFrameSize)
	}

	frames = append(frames, payload[:frameSize], payload[frameSize:])

	return frames, nil
}

func parsePacketFramesCode2(in []byte, frames [][]byte) ([][]byte, error) {
	// [R4] Code 2 must have enough bytes after the TOC to decode a valid
	// first-frame length.
	frameSize, bytesRead, err := parseFrameLength(in[1:])
	if err != nil {
		return nil, err
	}

	firstFrameStart := 1 + bytesRead
	firstFrameEnd := firstFrameStart + frameSize
	// [R4] The signaled first-frame length must fit in the remaining bytes.
	if firstFrameEnd > len(in) {
		return nil, fmt.Errorf("%w: first frame overruns packet", errMalformedPacket)
	}

	// [R2] The second Code 2 frame has an implicit length from the remainder.
	secondFrameSize := len(in) - firstFrameEnd
	if secondFrameSize > maxOpusFrameSize {
		return nil, fmt.Errorf("%w: frame size %d exceeds %d", errMalformedPacket, secondFrameSize, maxOpusFrameSize)
	}

	frames = append(frames, in[firstFrameStart:firstFrameEnd], in[firstFrameEnd:])

	return frames, nil
}

func parsePacketPadding(in []byte, offset int) (newOffset int, payloadEnd int, err error) {
	remaining := len(in) - offset
	for {
		// [R6][R7] Padding length bytes are part of the Code 3 header and
		// must be present before any frame data.
		if remaining <= 0 {
			return 0, 0, fmt.Errorf("%w: truncated padding length", errMalformedPacket)
		}

		paddingByte := int(in[offset])
		offset++
		remaining--
		paddingLength := paddingByte
		if paddingByte == 255 {
			paddingLength = 254
		}
		// RFC 8251 Section 4 hardens the reference parser by decrementing the
		// remaining packet length as each padding byte is consumed, rather than
		// accumulating a potentially overflowing padding total.
		if paddingLength > remaining {
			return 0, 0, fmt.Errorf("%w: padding overruns packet", errMalformedPacket)
		}
		remaining -= paddingLength
		if paddingByte == 255 {
			continue
		}

		break
	}

	return offset, offset + remaining, nil
}

func parsePacketFramesCode3(in []byte, tocHeader tableOfContentsHeader, frames [][]byte) ([][]byte, error) {
	// [R6][R7] Code 3 packets need at least TOC + frame count bytes.
	if len(in) < 2 {
		return nil, fmt.Errorf("%w: code 3 packet missing frame count byte", errMalformedPacket)
	}

	isVBR, hasPadding, frameCount := parseFrameCountByte(in[1])
	// [R5] Code 3 packets must contain at least one frame.
	if frameCount == 0 {
		return nil, fmt.Errorf("%w: code 3 frame count must not be zero", errMalformedPacket)
	}

	// [R5] Total audio duration in a packet is capped at 120 ms.
	if int(frameCount)*tocHeader.configuration().frameDuration().nanoseconds() > maxOpusPacketDurationNanosecond {
		return nil, fmt.Errorf("%w: packet duration exceeds 120 ms", errMalformedPacket)
	}

	offset := 2
	payloadEnd := len(in)
	var err error
	if hasPadding {
		offset, payloadEnd, err = parsePacketPadding(in, offset)
		if err != nil {
			return nil, err
		}
	}

	// [R6] In CBR Code 3, the padding-length bytes plus trailing padding
	// must fit within the packet, leaving at least TOC + frame count.
	// [R7] In VBR Code 3, the same bound applies before frame data.
	if payloadEnd < offset {
		return nil, fmt.Errorf("%w: padding overruns packet", errMalformedPacket)
	}

	if !isVBR {
		return parsePacketFramesCode3CBR(in, offset, payloadEnd, frameCount, frames)
	}

	return parsePacketFramesCode3VBR(in, offset, payloadEnd, frameCount, frames)
}

func parsePacketFramesCode3CBR(
	in []byte,
	offset, payloadEnd int,
	frameCount byte,
	frames [][]byte,
) ([][]byte, error) {
	payloadSize := payloadEnd - offset
	// [R6] CBR payload size must be an integer multiple of M frames.
	if payloadSize%int(frameCount) != 0 {
		return nil, fmt.Errorf("%w: CBR payload not divisible by frame count", errMalformedPacket)
	}

	// [R2] CBR Code 3 uses an implicit equal frame length.
	frameSize := payloadSize / int(frameCount)
	if frameSize > maxOpusFrameSize {
		return nil, fmt.Errorf("%w: frame size %d exceeds %d", errMalformedPacket, frameSize, maxOpusFrameSize)
	}

	for range int(frameCount) {
		frames = append(frames, in[offset:offset+frameSize])
		offset += frameSize
	}

	return frames, nil
}

func parsePacketFramesCode3VBR(
	in []byte,
	offset, payloadEnd int,
	frameCount byte,
	frames [][]byte,
) ([][]byte, error) {
	var frameSizeStorage [maxOpusFramesPerPacket - 1]int
	frameSizes := frameSizeStorage[:0]
	for range int(frameCount) - 1 {
		// [R7] VBR Code 3 must have enough header bytes to decode each of the
		// first M-1 frame lengths.
		frameSize, bytesRead, err := parseFrameLength(in[offset:payloadEnd])
		if err != nil {
			return nil, err
		}

		offset += bytesRead
		frameSizes = append(frameSizes, frameSize)
	}

	for _, frameSize := range frameSizes {
		// [R7] The first M-1 VBR frames must fit before the final implicit
		// frame and any trailing padding.
		if offset+frameSize > payloadEnd {
			return nil, fmt.Errorf("%w: VBR frame overruns packet", errMalformedPacket)
		}

		frames = append(frames, in[offset:offset+frameSize])
		offset += frameSize
	}

	// [R2] The final VBR Code 3 frame has an implicit length from the
	// remaining payload.
	lastFrameSize := payloadEnd - offset
	if lastFrameSize < 0 {
		return nil, fmt.Errorf("%w: VBR payload underrun", errMalformedPacket)
	}
	if lastFrameSize > maxOpusFrameSize {
		return nil, fmt.Errorf("%w: frame size %d exceeds %d", errMalformedPacket, lastFrameSize, maxOpusFrameSize)
	}
	frames = append(frames, in[offset:payloadEnd])

	return frames, nil
}

func parsePacketFrames(in []byte, tocHeader tableOfContentsHeader) ([][]byte, error) {
	return parsePacketFramesInto(in, tocHeader, nil)
}

func parsePacketFramesInto(in []byte, tocHeader tableOfContentsHeader, frames [][]byte) ([][]byte, error) {
	// [R1] A well-formed Opus packet contains at least one byte for the TOC.
	if len(in) < 1 {
		return nil, fmt.Errorf("%w: %w", errMalformedPacket, errTooShortForTableOfContentsHeader)
	}

	switch tocHeader.frameCode() {
	case frameCodeOneFrame:
		return parsePacketFramesCode0(in, frames)
	case frameCodeTwoEqualFrames:
		return parsePacketFramesCode1(in, frames)
	case frameCodeTwoDifferentFrames:
		return parsePacketFramesCode2(in, frames)
	case frameCodeArbitraryFrames:
		return parsePacketFramesCode3(in, tocHeader, frames)
	default:
		return nil, fmt.Errorf("%w: %d", errUnsupportedFrameCode, tocHeader.frameCode())
	}
}

func (d *Decoder) decode(
	in []byte,
	out []float32,
) (
	bandwidth Bandwidth,
	decodedSampleRate int,
	isStereo bool,
	sampleCount int,
	decodedChannelCount int,
	err error,
) {
	return d.decodePacket(in, out, false)
}

// decodePacket decodes a packet, or with fec set only the in-band FEC that
// its first frame carries for the audio before it.
func (d *Decoder) decodePacket(
	in []byte,
	out []float32,
	fec bool,
) (
	bandwidth Bandwidth,
	decodedSampleRate int,
	isStereo bool,
	sampleCount int,
	decodedChannelCount int,
	err error,
) {
	if len(in) < 1 {
		return 0, 0, false, 0, 0, errTooShortForTableOfContentsHeader
	}

	tocHeader := tableOfContentsHeader(in[0])
	cfg := tocHeader.configuration()

	var encodedFrames [][]byte
	if tocHeader.frameCode() == frameCodeOneFrame {
		// [R2] Code 0 uses an implicit frame length for the whole payload, so it
		// must not exceed the 1275-byte maximum.
		if len(in[1:]) > maxOpusFrameSize {
			return 0, 0, false, 0, 0, fmt.Errorf(
				"%w: frame size %d exceeds %d",
				errMalformedPacket,
				len(in[1:]),
				maxOpusFrameSize,
			)
		}
		var singleFrame [1][]byte
		singleFrame[0] = in[1:]
		encodedFrames = singleFrame[:]
	} else {
		var err error
		defer clear(d.packetFrames[:])
		encodedFrames, err = parsePacketFramesInto(in, tocHeader, d.packetFrames[:0])
		if err != nil {
			return 0, 0, false, 0, 0, err
		}
	}

	if fec {
		// Only the first frame can carry redundancy for the lost audio.
		encodedFrames = encodedFrames[:1]
	}

	switch cfg.mode() {
	case configurationModeSilkOnly:
		d.resetModeState(configurationModeSilkOnly)

		return d.decodeSilkFrames(cfg, tocHeader, encodedFrames, out, fec)
	case configurationModeCELTOnly:
		return d.decodeCeltFrames(cfg, tocHeader, encodedFrames, out)
	case configurationModeHybrid:
		d.resetModeState(configurationModeHybrid)

		return d.decodeHybridFrames(cfg, tocHeader, encodedFrames, out, fec)
	default:
		return 0, 0, false, 0, 0, fmt.Errorf("%w: %d", errUnsupportedConfigurationMode, cfg.mode())
	}
}

// decodeCeltFrames keeps CELT synthesis in the internal 48 kHz mode while
// emitting PCM at the caller-requested Opus API output rate.
func (d *Decoder) decodeCeltFrames(
	cfg configuration,
	tocHeader tableOfContentsHeader,
	encodedFrames [][]byte,
	out []float32,
) (
	bandwidth Bandwidth,
	decodedSampleRate int,
	isStereo bool,
	sampleCount int,
	decodedChannelCount int,
	err error,
) {
	frameSampleCount := cfg.celtFrameSampleCount()
	outputFrameSampleCount := sampleCountAtRate(frameSampleCount, d.sampleRate)
	streamChannelCount := 1
	if tocHeader.isStereo() {
		streamChannelCount = 2
	}
	decodedChannelCount = d.channels
	if decodedChannelCount == 0 {
		decodedChannelCount = streamChannelCount
	}
	requiredSamples := outputFrameSampleCount * len(encodedFrames) * decodedChannelCount
	if cap(out) < requiredSamples {
		d.silkBuffer = make([]float32, requiredSamples)
		out = d.silkBuffer
	}
	out = out[:requiredSamples]
	clear(out)

	startBand, endBand, err := d.celtDecoder.Mode().BandRangeForSampleRate(cfg.bandwidth().SampleRate())
	if err != nil {
		return 0, 0, false, 0, 0, err
	}
	// Hybrid PLC still needs the previous CELT state.
	transition, err := d.decodeTransitionToCELT(encodedFrames[0], outputFrameSampleCount)
	if err != nil {
		return 0, 0, false, 0, 0, err
	}
	d.resetModeState(configurationModeCELTOnly)
	frameOutputSamples := outputFrameSampleCount * decodedChannelCount
	for i, encodedFrame := range encodedFrames {
		frameOut := out[i*frameOutputSamples : (i+1)*frameOutputSamples]
		if err = d.celtDecoder.DecodeToSampleRate(
			encodedFrame,
			frameOut,
			tocHeader.isStereo(),
			decodedChannelCount,
			frameSampleCount,
			startBand,
			endBand,
			d.sampleRate,
		); err != nil {
			return 0, 0, false, 0, 0, err
		}
		d.previousMode = configurationModeCELTOnly
		d.previousRedundancy = false
		if len(encodedFrame) <= 1 {
			d.rangeFinal = 0
		} else {
			d.rangeFinal = d.celtDecoder.FinalRange()
		}
	}

	if transition != nil {
		d.applyModeTransition(out, transition, decodedChannelCount)
	}

	return cfg.bandwidth(), d.sampleRate, tocHeader.isStereo(), requiredSamples, decodedChannelCount, nil
}

func (d *Decoder) decodeTransitionToCELT(firstFrame []byte, frameSamples int) ([]float32, error) {
	if len(firstFrame) <= 1 || d.previousRedundancy ||
		(d.previousMode != configurationModeSilkOnly && d.previousMode != configurationModeHybrid) {
		return nil, nil
	}

	samples := min(frameSamples, celtRedundantFrameSampleCount(d.sampleRate))
	audio := make([]float32, samples*d.channels)
	var err error
	if d.previousMode == configurationModeHybrid {
		err = d.decodeHybridPLCFrame(audio, samples)
	} else {
		err = d.decodeSilkPLCFrame(audio, samples, d.lastPacketBandwidth, false)
	}
	if err != nil {
		return nil, err
	}

	return audio, nil
}

func (d *Decoder) decodeTransitionFromCELT(encodedFrame []byte, hasRedundancy bool) ([]float32, error) {
	if len(encodedFrame) <= 1 || d.previousMode != configurationModeCELTOnly || hasRedundancy {
		return nil, nil
	}

	samples := celtRedundantFrameSampleCount(d.sampleRate)
	audio := make([]float32, samples*d.channels)
	if err := d.decodeCeltPLCFrame(audio, samples, false); err != nil {
		return nil, err
	}

	return audio, nil
}

// decodeHybridFrames combines the SILK and CELT layers for Hybrid packets.
//
//nolint:cyclop // Mirrors the reference mode/channel transition branches.
func (d *Decoder) decodeHybridFrames(
	cfg configuration,
	tocHeader tableOfContentsHeader,
	encodedFrames [][]byte,
	out []float32,
	fec bool,
) (
	bandwidth Bandwidth,
	decodedSampleRate int,
	isStereo bool,
	sampleCount int,
	decodedChannelCount int,
	err error,
) {
	frameSampleCount := cfg.hybridFrameSampleCount()
	outputFrameSampleCount := sampleCountAtRate(frameSampleCount, d.sampleRate)
	streamChannelCount := 1
	if tocHeader.isStereo() {
		streamChannelCount = 2
	}
	silkStereoToMono := d.channels == 2 && streamChannelCount == 1 && d.silkStreamChannels == 2 &&
		d.hybridSilkChannels == 2
	decodedChannelCount = d.channels
	if decodedChannelCount == 0 {
		decodedChannelCount = streamChannelCount
	}
	requiredSamples := outputFrameSampleCount * len(encodedFrames) * decodedChannelCount
	if cap(out) < requiredSamples {
		d.silkBuffer = make([]float32, requiredSamples)
		out = d.silkBuffer
	}
	out = out[:requiredSamples]
	for i := range out {
		out[i] = 0
	}

	startBand, endBand, err := d.celtDecoder.Mode().HybridBandRange(cfg.bandwidth().SampleRate())
	if err != nil {
		return 0, 0, false, 0, 0, err
	}
	frameOutputSamples := outputFrameSampleCount * decodedChannelCount
	silkSamplesPerChannel := frameSampleCount * BandwidthWideband.SampleRate() / celtSampleRate
	for i, encodedFrame := range encodedFrames {
		frameOut := out[i*frameOutputSamples : (i+1)*frameOutputSamples]
		if err = d.decodeHybridFrame(
			encodedFrame,
			frameOut,
			tocHeader.isStereo(),
			streamChannelCount,
			decodedChannelCount,
			frameSampleCount,
			outputFrameSampleCount,
			silkSamplesPerChannel,
			cfg.frameDuration().nanoseconds(),
			startBand,
			endBand,
			silkStereoToMono && i == 0,
			fec,
		); err != nil {
			return 0, 0, false, 0, 0, err
		}
	}
	d.silkStreamChannels = streamChannelCount

	return cfg.bandwidth(), d.sampleRate, tocHeader.isStereo(), requiredSamples, decodedChannelCount, nil
}

type hybridRedundancy struct {
	present     bool
	celtToSilk  bool
	celtDataLen int
	endBand     int
	data        []byte
	audio       []float32
	rng         uint32
}

// decodeHybridFrame follows RFC 6716 Sections 4.5.1 and 4.5.2 for one Hybrid
// frame: decode shared-range SILK, split optional CELT redundancy, decode CELT,
// then apply the required transition cross-lap when redundancy is present.
//
//nolint:cyclop
func (d *Decoder) decodeHybridFrame(
	encodedFrame []byte,
	out []float32,
	isStereo bool,
	streamChannelCount int,
	outputChannelCount int,
	frameSampleCount int,
	outputFrameSampleCount int,
	silkSamplesPerChannel int,
	frameNanoseconds int,
	startBand int,
	endBand int,
	silkStereoToMono bool,
	fec bool,
) error {
	d.rangeDecoder.Init(encodedFrame)

	silkOutputChannelCount := min(streamChannelCount, outputChannelCount)
	silkInternal := resizeFloat32Buffer(&d.hybridSilkBuffer, silkSamplesPerChannel*silkOutputChannelCount)
	decodeSilk := d.silkDecoder.DecodeWithRangeToChannels
	if fec {
		decodeSilk = d.silkDecoder.DecodeFECWithRangeToChannels
	}
	if err := decodeSilk(
		&d.rangeDecoder,
		silkInternal,
		isStereo,
		silkOutputChannelCount,
		frameNanoseconds,
		silk.Bandwidth(BandwidthWideband),
	); err != nil {
		return err
	}

	// opus_decode_frame() does not look for transition redundancy when
	// decoding FEC; the CELT layer is concealed instead.
	redundancy := hybridRedundancy{celtDataLen: len(encodedFrame)}
	if !fec {
		redundancy = d.decodeHybridRedundancyHeader(encodedFrame)
	}
	transition, err := d.decodeTransitionFromCELT(encodedFrame, redundancy.present)
	if err != nil {
		return err
	}
	if redundancy.present && redundancy.celtToSilk {
		if err = d.decodeHybridRedundantFrame(&redundancy, isStereo, outputChannelCount, endBand); err != nil {
			return err
		}
	}
	if d.previousMode != configurationModeHybrid && d.previousMode != 0 && !d.previousRedundancy {
		d.celtDecoder.Reset()
		clear(d.celtBuffer)
	}
	if fec {
		err = d.celtDecoder.DecodeToSampleRate(
			nil, out, isStereo, outputChannelCount, frameSampleCount, startBand, endBand, d.sampleRate,
		)
	} else {
		err = d.celtDecoder.DecodeWithRangeToSampleRate(
			encodedFrame[:redundancy.celtDataLen],
			out,
			isStereo,
			outputChannelCount,
			frameSampleCount,
			startBand,
			endBand,
			d.sampleRate,
			&d.rangeDecoder,
		)
	}
	if err != nil {
		return err
	}

	silkResampleInput := silkInternal
	silkResampleChannelCount := silkOutputChannelCount
	if silkStereoToMono {
		silkResampleChannelCount = 2
		silkResampleInput = resizeFloat32Buffer(&d.hybridSilkTransition, len(silkInternal)*2)
		for i, s := range slices.Backward(silkInternal) {
			silkResampleInput[2*i] = s
			silkResampleInput[2*i+1] = s
		}
	}
	silkPCM := resizeFloat32Buffer(&d.hybridSilkPCM, outputFrameSampleCount*silkResampleChannelCount)
	if err = d.resampleHybridSilk(silkResampleInput, silkPCM, silkResampleChannelCount); err != nil {
		return err
	}
	d.addHybridSilk(out, silkPCM, silkResampleChannelCount, outputChannelCount, outputFrameSampleCount)
	if redundancy.present && !redundancy.celtToSilk {
		d.celtDecoder.Reset()
		clear(d.celtBuffer)
		if err = d.decodeHybridRedundantFrame(&redundancy, isStereo, outputChannelCount, endBand); err != nil {
			return err
		}
		fadeSampleCount := celtFadeSampleCount(d.sampleRate)
		fadeStart := (outputFrameSampleCount - fadeSampleCount) * outputChannelCount
		redundantStart := fadeSampleCount * outputChannelCount
		celt.SmoothFadeWithSampleRate(
			out[fadeStart:],
			redundancy.audio[redundantStart:],
			out[fadeStart:],
			fadeSampleCount,
			outputChannelCount,
			d.sampleRate,
		)
	}
	if redundancy.present && redundancy.celtToSilk &&
		(d.previousMode != configurationModeSilkOnly || d.previousRedundancy) {
		transition = redundancy.audio
	}
	if transition != nil {
		d.applyModeTransition(out, transition, outputChannelCount)
	}
	switch {
	case len(encodedFrame) <= 1:
		d.rangeFinal = 0
	case fec:
		// libopus reports the CELT state range, which the concealment of
		// the CELT layer above has just advanced.
		d.rangeFinal = d.celtDecoder.StateRange()
	default:
		d.rangeFinal = d.rangeDecoder.FinalRange() ^ redundancy.rng
	}
	d.previousMode = configurationModeHybrid
	d.previousRedundancy = redundancy.present && !redundancy.celtToSilk

	return nil
}

// decodeHybridRedundancyHeader parses the Hybrid transition side information
// from RFC 6716 Sections 4.5.1.1 through 4.5.1.3.
//
//nolint:gosec
func (d *Decoder) decodeHybridRedundancyHeader(
	encodedFrame []byte,
) hybridRedundancy {
	redundancy := hybridRedundancy{celtDataLen: len(encodedFrame)}
	if int(d.rangeDecoder.Tell())+17+20 > 8*len(encodedFrame) {
		return redundancy
	}
	if d.rangeDecoder.DecodeSymbolLogP(12) == 0 {
		return redundancy
	}

	celtToSilk := d.rangeDecoder.DecodeSymbolLogP(1) != 0
	redundancyBytesRaw, _ := d.rangeDecoder.DecodeUniform(256)
	redundancyBytes := int(redundancyBytesRaw) + 2
	redundancy.celtDataLen -= redundancyBytes
	if redundancy.celtDataLen < 0 || redundancy.celtDataLen*8 < int(d.rangeDecoder.Tell()) {
		return hybridRedundancy{celtDataLen: len(encodedFrame)}
	}
	d.rangeDecoder.SetStorageSize(redundancy.celtDataLen)
	redundancy.present = true
	redundancy.celtToSilk = celtToSilk
	redundancy.data = encodedFrame[redundancy.celtDataLen:]

	return redundancy
}

// decodeSilkOnlyRedundancyHeader parses the SILK-only variant of the transition
// side information defined by RFC 6716 Sections 4.5.1.1 and 4.5.1.2.
//
//nolint:gosec
func (d *Decoder) decodeSilkOnlyRedundancyHeader(
	encodedFrame []byte,
	bandwidth Bandwidth,
) (hybridRedundancy, error) {
	redundancy := hybridRedundancy{celtDataLen: len(encodedFrame)}
	if int(d.rangeDecoder.Tell())+17 > 8*len(encodedFrame) {
		return redundancy, nil
	}

	celtToSilk := d.rangeDecoder.DecodeSymbolLogP(1) != 0
	redundancyBytes := len(encodedFrame) - int((d.rangeDecoder.Tell()+7)>>3)
	redundancy.celtDataLen -= redundancyBytes
	if redundancyBytes <= 0 || redundancy.celtDataLen < 0 || redundancy.celtDataLen*8 < int(d.rangeDecoder.Tell()) {
		return hybridRedundancy{celtDataLen: len(encodedFrame)}, nil
	}
	d.rangeDecoder.SetStorageSize(redundancy.celtDataLen)

	endBand, err := d.celtEndBandForSilkBandwidth(bandwidth)
	if err != nil {
		return redundancy, err
	}
	redundancy.present = true
	redundancy.celtToSilk = celtToSilk
	redundancy.data = encodedFrame[redundancy.celtDataLen:]
	redundancy.endBand = endBand

	return redundancy, nil
}

// celtEndBandForSilkBandwidth selects the redundant CELT bandwidth required by
// RFC 6716 Section 4.5.1.4; MB SILK transitions use WB CELT bandwidth.
func (d *Decoder) celtEndBandForSilkBandwidth(bandwidth Bandwidth) (int, error) {
	sampleRate := bandwidth.SampleRate()
	if bandwidth == BandwidthMediumband {
		sampleRate = BandwidthWideband.SampleRate()
	}
	_, endBand, err := d.celtDecoder.Mode().BandRangeForSampleRate(sampleRate)

	return endBand, err
}

// decodeHybridRedundantFrame decodes the fixed 5 ms redundant CELT frame from
// RFC 6716 Section 4.5.1.4.
func (d *Decoder) decodeHybridRedundantFrame(
	redundancy *hybridRedundancy,
	isStereo bool,
	outputChannelCount int,
	endBand int,
) error {
	redundantOutputSamples := celtRedundantFrameSampleCount(d.sampleRate)
	redundancy.audio = make([]float32, redundantOutputSamples*outputChannelCount)
	if err := d.celtDecoder.DecodeToSampleRate(
		redundancy.data,
		redundancy.audio,
		isStereo,
		outputChannelCount,
		hybridRedundantFrameSampleCount,
		0,
		endBand,
		d.sampleRate,
	); err != nil {
		return err
	}
	redundancy.rng = d.celtDecoder.FinalRange()

	return nil
}

// resampleHybridSilk lifts the Hybrid packet's WB SILK layer into the decoder's
// output-rate domain before the two layers are summed.
func (d *Decoder) resampleHybridSilk(in []float32, out []float32, channelCount int) error {
	if d.hybridSilkChannels == 0 {
		for i := range d.hybridSilkResampler {
			if err := d.hybridSilkResampler[i].Init(BandwidthWideband.SampleRate(), d.sampleRate); err != nil {
				return err
			}
		}
	}
	if channelCount == 2 && d.hybridSilkChannels == 1 {
		d.hybridSilkResampler[1].CopyStateFrom(&d.hybridSilkResampler[0])
	}
	d.hybridSilkChannels = channelCount

	samplesPerChannel := len(in) / channelCount
	resampledSamplesPerChannel := len(out) / channelCount
	for channelIndex := range channelCount {
		if err := d.resampleHybridSilkChannel(
			in,
			out,
			channelIndex,
			channelCount,
			samplesPerChannel,
			resampledSamplesPerChannel,
		); err != nil {
			return err
		}
	}

	return nil
}

func (d *Decoder) resampleHybridSilkChannel(
	in []float32,
	out []float32,
	channelIndex, channelCount, samplesPerChannel, resampledSamplesPerChannel int,
) error {
	if cap(d.resampleChannelIn[channelIndex]) < samplesPerChannel {
		d.resampleChannelIn[channelIndex] = make([]float32, samplesPerChannel)
	}
	if cap(d.resampleChannelOut[channelIndex]) < resampledSamplesPerChannel {
		d.resampleChannelOut[channelIndex] = make([]float32, resampledSamplesPerChannel)
	}
	channelIn := d.resampleChannelIn[channelIndex][:samplesPerChannel]
	channelOut := d.resampleChannelOut[channelIndex][:resampledSamplesPerChannel]
	for i := range samplesPerChannel {
		channelIn[i] = in[(i*channelCount)+channelIndex]
	}
	if err := d.hybridSilkResampler[channelIndex].Resample(channelIn, channelOut); err != nil {
		return err
	}
	for i := range resampledSamplesPerChannel {
		out[(i*channelCount)+channelIndex] = channelOut[i]
	}

	return nil
}

// addHybridSilk combines the decoded WB SILK contribution with the CELT layer
// after both are represented in the decoder's output-rate domain.
func (d *Decoder) addHybridSilk(
	out []float32,
	silkPCM []float32,
	streamChannelCount int,
	outputChannelCount int,
	samplesPerChannel int,
) {
	for i := range silkPCM {
		silkPCM[i] = float32(decoderFloat32ToSigned16(silkPCM[i])) / 32768
	}
	for sample := range samplesPerChannel {
		silkIndex := sample * streamChannelCount
		outIndex := sample * outputChannelCount
		switch {
		case streamChannelCount == outputChannelCount:
			for channel := range outputChannelCount {
				out[outIndex+channel] += silkPCM[silkIndex+channel]
			}
		case streamChannelCount == 1 && outputChannelCount == 2:
			out[outIndex] += silkPCM[silkIndex]
			out[outIndex+1] += silkPCM[silkIndex]
		case streamChannelCount == 2 && outputChannelCount == 1:
			out[outIndex] += 0.5 * (silkPCM[silkIndex] + silkPCM[silkIndex+1])
		}
	}
}

// decodeSilkFrames handles ordinary SILK packets plus the redundant CELT side
// data that RFC 6716 Section 4.5.1 allows on mode transitions.
//
//nolint:cyclop,gocognit // Mirrors the reference SILK/redundancy transition branches.
func (d *Decoder) decodeSilkFrames(
	cfg configuration,
	tocHeader tableOfContentsHeader,
	encodedFrames [][]byte,
	out []float32,
	fec bool,
) (
	bandwidth Bandwidth,
	decodedSampleRate int,
	isStereo bool,
	sampleCount int,
	decodedChannelCount int,
	err error,
) {
	frameSamplesPerChannel := cfg.silkFrameSampleCount()
	streamChannelCount := 1
	if tocHeader.isStereo() {
		streamChannelCount = 2
	}
	decodeChannelCount := silkOutputChannelCount(tocHeader.isStereo(), d.channels)
	stereoToMono := d.channels == 2 && streamChannelCount == 1 && d.silkStreamChannels == 2 &&
		d.silkResamplerBandwidth == cfg.bandwidth()
	decodedChannelCount = decodeChannelCount
	if stereoToMono {
		decodedChannelCount = 2
	}
	frameSampleCount := frameSamplesPerChannel * decodeChannelCount
	d.clearSilkRedundancyTransitions()
	decodedSamples := frameSampleCount * len(encodedFrames)
	requiredSamples := frameSamplesPerChannel * decodedChannelCount * len(encodedFrames)
	if cap(out) < requiredSamples {
		d.silkBuffer = make([]float32, requiredSamples)
		out = d.silkBuffer
	}
	out = out[:requiredSamples]
	d.silkBuffer = out
	for i := range out {
		out[i] = 0
	}

	for i, encodedFrame := range encodedFrames {
		previousMode := d.previousMode
		previousRedundancy := d.previousRedundancy
		frameOut := out[i*frameSampleCount : (i+1)*frameSampleCount]
		d.rangeDecoder.Init(encodedFrame)
		decodeSilk := d.silkDecoder.DecodeWithRangeToChannels
		if fec {
			decodeSilk = d.silkDecoder.DecodeFECWithRangeToChannels
		}
		err := decodeSilk(
			&d.rangeDecoder,
			frameOut,
			tocHeader.isStereo(),
			decodeChannelCount,
			cfg.frameDuration().nanoseconds(),
			silk.Bandwidth(cfg.bandwidth()),
		)
		if err != nil {
			return 0, 0, false, 0, 0, err
		}
		var redundancy hybridRedundancy
		if !fec {
			redundancy, err = d.decodeSilkOnlyRedundancyHeader(encodedFrame, cfg.bandwidth())
			if err != nil {
				return 0, 0, false, 0, 0, err
			}
		}
		transition, err := d.decodeTransitionFromCELT(encodedFrame, redundancy.present)
		if err != nil {
			return 0, 0, false, 0, 0, err
		}
		if transition != nil {
			d.silkRedundancyFades = append(d.silkRedundancyFades, silkRedundancyFade{
				celtToSilk:   true,
				audio:        transition,
				channelCount: d.channels,
			})
		}
		if redundancy.present && redundancy.celtToSilk {
			if err = d.decodeHybridRedundantFrame(
				&redundancy,
				tocHeader.isStereo(),
				d.channels,
				redundancy.endBand,
			); err != nil {
				return 0, 0, false, 0, 0, err
			}
		}
		if previousMode == configurationModeHybrid &&
			(!redundancy.present || !redundancy.celtToSilk || !previousRedundancy) {
			endBand, bandErr := d.celtEndBandForSilkBandwidth(cfg.bandwidth())
			if bandErr != nil {
				return 0, 0, false, 0, 0, bandErr
			}
			fadeSampleCount := celtFadeSampleCount(d.sampleRate)
			transitionAudio := make([]float32, fadeSampleCount*d.channels)
			if err = d.celtDecoder.DecodeToSampleRate(
				[]byte{0xff, 0xff},
				transitionAudio,
				tocHeader.isStereo(),
				d.channels,
				hybridFadeSampleCount,
				0,
				endBand,
				d.sampleRate,
			); err != nil {
				return 0, 0, false, 0, 0, err
			}
			d.silkCeltAdditions = append(d.silkCeltAdditions, silkCeltAddition{
				audio:        transitionAudio,
				startSample:  i * frameSamplesPerChannel * d.sampleRate / cfg.bandwidth().SampleRate(),
				channelCount: d.channels,
			})
		}
		if redundancy.present && !redundancy.celtToSilk {
			d.celtDecoder.Reset()
			clear(d.celtBuffer)
			if err = d.decodeHybridRedundantFrame(
				&redundancy,
				tocHeader.isStereo(),
				d.channels,
				redundancy.endBand,
			); err != nil {
				return 0, 0, false, 0, 0, err
			}
		}
		if redundancy.present &&
			(!redundancy.celtToSilk || previousMode != configurationModeSilkOnly || previousRedundancy) {
			d.silkRedundancyFades = append(d.silkRedundancyFades, silkRedundancyFade{
				celtToSilk:       redundancy.celtToSilk,
				audio:            redundancy.audio,
				startSample:      i * frameSamplesPerChannel * d.sampleRate / cfg.bandwidth().SampleRate(),
				frameSampleCount: frameSamplesPerChannel * d.sampleRate / cfg.bandwidth().SampleRate(),
				channelCount:     d.channels,
			})
		}
		if len(encodedFrame) <= 1 {
			d.rangeFinal = 0
		} else {
			d.rangeFinal = d.rangeDecoder.FinalRange() ^ redundancy.rng
		}
		d.previousMode = configurationModeSilkOnly
		d.previousRedundancy = redundancy.present && !redundancy.celtToSilk
	}
	if stereoToMono {
		for i := decodedSamples - 1; i >= 0; i-- {
			out[2*i] = out[i]
			out[2*i+1] = out[i]
		}
	}
	d.silkStreamChannels = streamChannelCount

	sampleCount = requiredSamples

	return cfg.bandwidth(), cfg.bandwidth().SampleRate(), tocHeader.isStereo(), sampleCount, decodedChannelCount, nil
}

func silkOutputChannelCount(isStereo bool, requestedChannelCount int) int {
	if isStereo && requestedChannelCount == 2 {
		return 2
	}

	return 1
}

//nolint:cyclop
func (d *Decoder) decodeToFloat32(
	in []byte,
	out []float32,
) (samplesPerChannel int, bandwidth Bandwidth, isStereo bool, err error) {
	if d.sampleRate == 0 {
		return 0, 0, false, errInvalidSampleRate
	}
	if d.channels == 0 {
		return 0, 0, false, errInvalidChannelCount
	}

	bandwidth, decodedSampleRate, isStereo, sampleCount, decodedChannelCount, err := d.decode(in, d.silkBuffer)
	if err != nil {
		return 0, 0, false, err
	}
	d.lastPacketBandwidth = bandwidth
	d.lastPacketIsStereo = isStereo

	samplesPerChannel, err = d.finishDecodeToFloat32(
		out,
		bandwidth,
		decodedSampleRate,
		sampleCount,
		decodedChannelCount,
	)
	if err != nil {
		return 0, 0, false, err
	}
	cfg := tableOfContentsHeader(in[0]).configuration()
	d.lastPacketFrameSamples = int(int64(d.sampleRate) * int64(cfg.frameDuration().nanoseconds()) / 1000000000)
	d.lastPacketMode = cfg.mode()

	return samplesPerChannel, bandwidth, isStereo, nil
}

//nolint:cyclop // Explicit mode dispatch and bounded frame segmentation match opus_decode_native.
func (d *Decoder) decodePLCToFloat32(out []float32) error {
	if err := d.validatePLCOutput(len(out)); err != nil {
		return err
	}

	if d.previousMode == 0 {
		clear(out)

		return nil
	}

	mode := d.previousMode
	if d.previousRedundancy {
		mode = configurationModeCELTOnly
	}
	remaining := len(out) / d.channels
	frameSamples := min(d.lastPacketFrameSamples, d.sampleRate/50)
	if frameSamples == 0 {
		frameSamples = remaining
	}
	for offset := 0; remaining > 0; {
		samplesPerChannel := min(remaining, frameSamples)
		frameOut := out[offset*d.channels : (offset+samplesPerChannel)*d.channels]
		var err error
		switch mode {
		case configurationModeSilkOnly:
			err = d.decodeSilkPLCFrame(frameOut, samplesPerChannel, d.lastPacketBandwidth, false)
		case configurationModeCELTOnly:
			err = d.decodeCeltPLCFrame(frameOut, samplesPerChannel, false)
		case configurationModeHybrid:
			err = d.decodeHybridPLCFrame(frameOut, samplesPerChannel)
		default:
			err = fmt.Errorf("%w: %d", errUnsupportedConfigurationMode, mode)
		}
		if err != nil {
			return err
		}
		offset += samplesPerChannel
		remaining -= samplesPerChannel
	}
	d.rangeFinal = 0
	d.previousMode = mode
	d.previousRedundancy = false

	return nil
}

func (d *Decoder) validatePLCOutput(sampleCount int) error {
	switch {
	case d.sampleRate == 0:
		return errInvalidSampleRate
	case d.channels == 0:
		return errInvalidChannelCount
	}

	twentyMilliseconds := d.sampleRate / 50 * d.channels
	// Redundancy ends in CELT state even when the main packet was SILK or
	// Hybrid, matching the mode selected by decodePLCToFloat32.
	mode := d.previousMode
	if mode != 0 && d.previousRedundancy {
		mode = configurationModeCELTOnly
	}
	switch sampleCount {
	case twentyMilliseconds:
		return nil
	case twentyMilliseconds / 8, twentyMilliseconds / 4, twentyMilliseconds / 2:
		if mode == configurationModeCELTOnly {
			return nil
		}
	case 2 * twentyMilliseconds, 3 * twentyMilliseconds:
		if mode == configurationModeSilkOnly {
			return nil
		}
	}

	return errInvalidPLCFrameSize
}

func (d *Decoder) decodeCeltPLCFrame(out []float32, samplesPerChannel int, hybrid bool) error {
	frameSampleCount := samplesPerChannel * celtSampleRate / d.sampleRate
	var (
		startBand int
		endBand   int
		err       error
	)
	if hybrid {
		startBand, endBand, err = d.celtDecoder.Mode().HybridBandRange(d.lastPacketBandwidth.SampleRate())
	} else {
		startBand, endBand, err = d.celtDecoder.Mode().BandRangeForSampleRate(d.lastPacketBandwidth.SampleRate())
	}
	if err != nil {
		return err
	}

	return d.celtDecoder.DecodeToSampleRate(
		nil,
		out,
		d.lastPacketIsStereo,
		d.channels,
		frameSampleCount,
		startBand,
		endBand,
		d.sampleRate,
	)
}

func (d *Decoder) decodeSilkPLCFrame(
	out []float32,
	samplesPerChannel int,
	bandwidth Bandwidth,
	hybrid bool,
) error {
	// SILK needs at least 10 ms even for a shorter transition.
	silkSamplesPerChannel := samplesPerChannel
	if samplesPerChannel == d.sampleRate/400 || samplesPerChannel == d.sampleRate/200 {
		silkSamplesPerChannel = d.sampleRate / 100
	}
	durationNanoseconds := int(int64(silkSamplesPerChannel) * 1000000000 / int64(d.sampleRate))
	internalChannelCount := silkOutputChannelCount(d.lastPacketIsStereo, d.channels)
	internalSamplesPerChannel := int(int64(bandwidth.SampleRate()) * int64(durationNanoseconds) / 1000000000)
	internal := resizeFloat32Buffer(&d.plcBuffer, internalSamplesPerChannel*internalChannelCount)
	if err := d.silkDecoder.DecodePLC(
		internal,
		d.lastPacketIsStereo,
		internalChannelCount,
		durationNanoseconds,
		silk.Bandwidth(bandwidth),
	); err != nil {
		return err
	}

	resampled := resizeFloat32Buffer(
		&d.plcOutputBuffer,
		silkSamplesPerChannel*internalChannelCount,
	)
	var err error
	if hybrid {
		err = d.resampleHybridSilk(internal, resampled, internalChannelCount)
	} else {
		err = d.resampleSilk(internal, resampled, internalChannelCount, bandwidth)
	}
	if err != nil {
		return err
	}

	if hybrid {
		d.addHybridSilk(out, resampled, internalChannelCount, d.channels, samplesPerChannel)
	} else {
		copyChannels(out, resampled, internalChannelCount, d.channels, samplesPerChannel)
	}

	return nil
}

func (d *Decoder) decodeHybridPLCFrame(out []float32, samplesPerChannel int) error {
	if err := d.decodeCeltPLCFrame(out, samplesPerChannel, true); err != nil {
		return err
	}

	return d.decodeSilkPLCFrame(out, samplesPerChannel, BandwidthWideband, true)
}

func copyChannels(out, in []float32, inputChannels, outputChannels, samplesPerChannel int) {
	for sample := range samplesPerChannel {
		inIndex := sample * inputChannels
		outIndex := sample * outputChannels
		switch {
		case inputChannels == outputChannels:
			copy(out[outIndex:outIndex+outputChannels], in[inIndex:inIndex+inputChannels])
		case inputChannels == 1 && outputChannels == 2:
			out[outIndex] = in[inIndex]
			out[outIndex+1] = in[inIndex]
		case inputChannels == 2 && outputChannels == 1:
			out[outIndex] = 0.5 * (in[inIndex] + in[inIndex+1])
		}
	}
}

func (d *Decoder) finishDecodeToFloat32(
	out []float32,
	bandwidth Bandwidth,
	decodedSampleRate int,
	sampleCount int,
	decodedChannelCount int,
) (samplesPerChannel int, err error) {
	defer func() {
		if err != nil {
			// Redundancy transitions belong to this packet only.
			d.clearSilkRedundancyTransitions()
		}
	}()

	samplesPerChannel = (sampleCount / decodedChannelCount) * d.sampleRate / decodedSampleRate
	if len(out) < samplesPerChannel*d.channels {
		return 0, errOutBufferTooSmall
	}

	requiredSamples := samplesPerChannel * decodedChannelCount
	resampleOut, useResampleBuffer := d.prepareResampleOutput(out, requiredSamples, decodedChannelCount)
	if err = d.writeDecodedOutput(
		resampleOut,
		bandwidth,
		decodedSampleRate,
		sampleCount,
		decodedChannelCount,
	); err != nil {
		return 0, err
	}
	if useResampleBuffer {
		d.applySilkTransitions(d.resampleBuffer, decodedChannelCount)
		d.copyResampledSamples(out, decodedChannelCount)
		if decodedChannelCount != d.channels {
			d.applySilkTransitions(out[:samplesPerChannel*d.channels], d.channels)
		}
		d.clearSilkRedundancyTransitions()
	}

	return samplesPerChannel, nil
}

func (d *Decoder) prepareResampleOutput(
	out []float32,
	requiredSamples int,
	decodedChannelCount int,
) (resampleOut []float32, useResampleBuffer bool) {
	if !d.needsResampleBuffer(decodedChannelCount) {
		// Direct output is safe when no channel remap or redundancy mix runs afterward.
		return out[:requiredSamples], false
	}

	if cap(d.resampleBuffer) < requiredSamples {
		d.resampleBuffer = make([]float32, requiredSamples)
	}
	d.resampleBuffer = d.resampleBuffer[:requiredSamples]

	return d.resampleBuffer, true
}

func (d *Decoder) needsResampleBuffer(decodedChannelCount int) bool {
	return decodedChannelCount != d.channels ||
		len(d.silkRedundancyFades) > 0 ||
		len(d.silkCeltAdditions) > 0
}

func (d *Decoder) clearSilkRedundancyTransitions() {
	d.silkRedundancyFades = d.silkRedundancyFades[:0]
	d.silkCeltAdditions = d.silkCeltAdditions[:0]
}

func (d *Decoder) writeDecodedOutput(
	out []float32,
	bandwidth Bandwidth,
	decodedSampleRate int,
	sampleCount int,
	decodedChannelCount int,
) error {
	decodedMode := d.previousMode
	switch {
	case decodedMode == configurationModeSilkOnly &&
		decodedSampleRate == bandwidth.SampleRate() &&
		bandwidth != BandwidthFullband:
		// The RFC SILK decoder resampler has delay even for same-rate copy paths.
		return d.resampleSilk(d.silkBuffer[:sampleCount], out, decodedChannelCount, bandwidth)
	case d.sampleRate == decodedSampleRate:
		copy(out, d.silkBuffer[:sampleCount])

		return nil
	default:
		return d.resampleSilk(d.silkBuffer[:sampleCount], out, decodedChannelCount, bandwidth)
	}
}

// applySilkTransitions applies the leading/trailing 2.5 ms cross-laps from
// RFC 6716 Section 4.5.1.4 after SILK output has been resampled. Transitions
// whose channel domain differs from the SILK working buffer are applied after
// the final API channel mapping, so CELT keeps independent per-output state.
//
//nolint:cyclop
func (d *Decoder) applySilkTransitions(out []float32, channelCount int) {
	fades := d.silkRedundancyFades
	additions := d.silkCeltAdditions
	fadeSampleCount := celtFadeSampleCount(d.sampleRate)
	for _, addition := range additions {
		if addition.channelCount != channelCount {
			continue
		}
		start := addition.startSample * channelCount
		if start < 0 || start+len(addition.audio) > len(out) {
			continue
		}
		for i, sample := range addition.audio {
			out[start+i] += sample
		}
	}
	for _, fade := range fades {
		if fade.channelCount != channelCount {
			continue
		}
		frameStart := fade.startSample * channelCount
		if fade.celtToSilk {
			transitionLen := 2 * fadeSampleCount * channelCount
			if frameStart+transitionLen > len(out) || len(fade.audio) != transitionLen {
				continue
			}
			d.applyModeTransition(out[frameStart:], fade.audio, channelCount)

			continue
		}

		fadeStart := (fade.startSample + fade.frameSampleCount - fadeSampleCount) * channelCount
		redundantStart := fadeSampleCount * channelCount
		if fadeStart < 0 || fadeStart+fadeSampleCount*channelCount > len(out) ||
			redundantStart+fadeSampleCount*channelCount > len(fade.audio) {
			continue
		}
		celt.SmoothFadeWithSampleRate(
			out[fadeStart:],
			fade.audio[redundantStart:],
			out[fadeStart:],
			fadeSampleCount,
			channelCount,
			d.sampleRate,
		)
	}
}

func (d *Decoder) copyResampledSamples(out []float32, channelCount int) {
	if channelCount == d.channels {
		copy(out, d.resampleBuffer)

		return
	}

	outIndex := 0
	for i := 0; i < len(d.resampleBuffer); i += channelCount {
		switch {
		case channelCount == 1 && d.channels == 2:
			out[outIndex] = d.resampleBuffer[i]
			out[outIndex+1] = d.resampleBuffer[i]
			outIndex += 2
		case channelCount == 2 && d.channels == 1:
			out[outIndex] = (d.resampleBuffer[i] + d.resampleBuffer[i+1]) / 2
			outIndex++
		}
	}
}

func float32ToInt16(in []float32, out []int16, sampleCount int) {
	for i := range sampleCount {
		out[i] = decoderFloat32ToSigned16(in[i])
	}
}

func float32ToInt16LittleEndian(in []float32, out []byte, sampleCount int) {
	for i := range sampleCount {
		quantized := uint16(decoderFloat32ToSigned16(in[i])) // #nosec G115 -- preserve the signed PCM bit pattern
		out[2*i] = byte(quantized & 0xff)                    // #nosec G115 -- explicitly select the low byte
		out[2*i+1] = byte(quantized >> 8)
	}
}

func decoderFloat32ToSigned16(sample float32) int16 {
	quantized := math.RoundToEven(float64(sample * 32768))
	if quantized < -32768 {
		quantized = -32768
	} else if quantized > 32767 {
		quantized = 32767
	}

	return int16(quantized)
}

func resizeFloat32Buffer(buffer *[]float32, sampleCount int) []float32 {
	if cap(*buffer) < sampleCount {
		*buffer = make([]float32, sampleCount)
	}
	*buffer = (*buffer)[:sampleCount]

	return *buffer
}

// Decode decodes the Opus bitstream into S16LE PCM.
func (d *Decoder) Decode(in, out []byte) (bandwidth Bandwidth, isStereo bool, err error) {
	if cap(d.floatBuffer) < len(out)/2 {
		d.floatBuffer = make([]float32, len(out)/2)
	}
	d.floatBuffer = d.floatBuffer[:len(out)/2]

	sampleCount, bandwidth, isStereo, err := d.decodeToFloat32(in, d.floatBuffer)
	if err != nil {
		return
	}

	// libopus soft-clips on the integer path only (OPTIONAL_CLIP in
	// src/opus_decoder.c), so an overshoot lands as a bent peak rather than a
	// hard-clipped one; DecodeFloat32 leaves that choice to the caller.
	softClip(d.floatBuffer[:sampleCount*d.channels], d.channels, &d.softClipMem)

	float32ToInt16LittleEndian(d.floatBuffer, out, sampleCount*d.channels)

	return
}

// DecodeFloat32 decodes the Opus bitstream into F32LE PCM.
func (d *Decoder) DecodeFloat32(in []byte, out []float32) (bandwidth Bandwidth, isStereo bool, err error) {
	_, bandwidth, isStereo, err = d.decodeToFloat32(in, out)
	if err == nil {
		d.softClipMem = softClipMemory{}
	}

	return
}

// DecodeToInt16 decodes Opus data into signed 16-bit PCM and returns the sample count per channel.
func (d *Decoder) DecodeToInt16(in []byte, out []int16) (int, error) {
	if cap(d.floatBuffer) < len(out) {
		d.floatBuffer = make([]float32, len(out))
	}
	d.floatBuffer = d.floatBuffer[:len(out)]

	sampleCount, _, _, err := d.decodeToFloat32(in, d.floatBuffer)
	if err != nil {
		return 0, err
	}

	softClip(d.floatBuffer[:sampleCount*d.channels], d.channels, &d.softClipMem)
	float32ToInt16(d.floatBuffer, out, sampleCount*d.channels)

	return sampleCount, nil
}

// DecodePLC recovers one missing packet into signed 16-bit PCM. SILK-only
// packets may be concealed atomically for 20, 40, or 60 ms according to the
// output length. CELT concealment supports 2.5, 5, 10, or 20 ms, including
// after a packet ending in CELT redundancy. Hybrid otherwise supports 20 ms.
// The output length counts interleaved samples at the configured output rate
// and channel count and must match the missing audio duration. Before the
// first packet, only 20 ms is accepted and produces silence. Unsupported
// lengths leave the output and decoder unchanged.
func (d *Decoder) DecodePLC(out []int16) error {
	if err := d.validatePLCOutput(len(out)); err != nil {
		return err
	}
	d.floatBuffer = resizeFloat32Buffer(&d.floatBuffer, len(out))
	if err := d.decodePLCToFloat32(d.floatBuffer); err != nil {
		return err
	}
	// libopus returns from its null-packet path before soft clipping. In
	// particular, preserve the received-packet clipping memory across loss.
	float32ToInt16(d.floatBuffer, out, len(out))

	return nil
}

// DecodeToFloat32 decodes Opus data into float32 PCM and returns the sample count per channel.
func (d *Decoder) DecodeToFloat32(in []byte, out []float32) (int, error) {
	sampleCount, _, _, err := d.decodeToFloat32(in, out)
	if err != nil {
		return 0, err
	}
	d.softClipMem = softClipMemory{}

	return sampleCount, nil
}
