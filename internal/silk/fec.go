// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package silk

import "github.com/pion/opus/internal/rangecoding"

// DecodeFECWithRangeToChannels decodes the low-bitrate redundancy (LBRR, the
// in-band FEC of RFC 6716 Section 4.2.4) carried in a SILK frame, recovering
// the audio of the frame before it. Frames without LBRR data are concealed.
// It mirrors silk_Decode() with lostFlag == FLAG_DECODE_LBRR: the LBRR frames
// are decoded through the regular decoder state and the regular payload that
// follows them is left unread.
func (d *Decoder) DecodeFECWithRangeToChannels(
	rangeDecoder *rangecoding.Decoder,
	out []float32,
	isStereo bool,
	outputChannelCount int,
	nanoseconds int,
	bandwidth Bandwidth,
) error {
	if rangeDecoder == nil {
		return errOutBufferTooSmall
	}
	d.rangeDecoder = *rangeDecoder
	err := d.decodeFECWithInitializedRange(out, isStereo, outputChannelCount == 2, nanoseconds, bandwidth)
	*rangeDecoder = d.rangeDecoder

	return err
}

func (d *Decoder) decodeFECWithInitializedRange(
	out []float32,
	isStereo bool,
	outputStereo bool,
	nanoseconds int,
	bandwidth Bandwidth,
) error {
	frameCount := silkFrameCount(nanoseconds)
	silkFrameNanoseconds := min(nanoseconds, nanoseconds20Ms)
	sfCount := subframeCount(silkFrameNanoseconds)
	subframeSize := d.samplesInSubframe(bandwidth)
	channelCount := 1
	if isStereo && outputStereo {
		channelCount = 2
	}
	switch {
	case frameCount == 0 || sfCount == 0:
		return errUnsupportedSilkFrameDuration
	case (subframeSize * sfCount * frameCount * channelCount) > len(out):
		return errOutBufferTooSmall
	}
	frameSampleCount := subframeSize * sfCount

	// silk_Decode() sets the rate of every coded channel at the start of the
	// packet, also for FEC, resetting prediction when it changes.
	d.resetPredictionForBandwidthChange(bandwidth)
	if isStereo {
		d.prepareFECSideChannel(bandwidth)
	}

	// The VAD bits are read but unused: LBRR frames are always coded as active.
	_, midPresent := d.decodeHeaderBitsInto(&d.midVoiceActivity, frameCount)
	if !isStereo {
		midFlags := d.decodeLowBitrateRedundancyFlagsInto(&d.midLBRRFlags, frameCount, midPresent)

		return d.decodeFECMono(out, midFlags, frameSampleCount, silkFrameNanoseconds, bandwidth)
	}

	_, sidePresent := d.decodeHeaderBitsInto(&d.sideVoiceActivity, frameCount)
	midFlags := d.decodeLowBitrateRedundancyFlagsInto(&d.midLBRRFlags, frameCount, midPresent)
	sideFlags := d.decodeLowBitrateRedundancyFlagsInto(&d.sideLBRRFlags, frameCount, sidePresent)

	return d.decodeFECStereo(out, midFlags, sideFlags, frameSampleCount, silkFrameNanoseconds, bandwidth, outputStereo)
}

func (d *Decoder) decodeFECMono(
	out []float32,
	flags []bool,
	frameSampleCount int,
	silkFrameNanoseconds int,
	bandwidth Bandwidth,
) error {
	for i := range flags {
		frameOut := out[i*frameSampleCount : (i+1)*frameSampleCount]
		if err := d.decodeFECFrame(frameOut, flags, i, silkFrameNanoseconds, bandwidth); err != nil {
			return err
		}
	}
	d.delayMono(out[:frameSampleCount*len(flags)])

	return nil
}

// decodeFECFrame decodes LBRR frame i of one channel, or conceals it when the
// encoder sent none. An LBRR frame is coded conditionally only on the LBRR
// frame directly before it in the same packet (dec_API.c).
func (d *Decoder) decodeFECFrame(
	out []float32,
	flags []bool,
	i int,
	silkFrameNanoseconds int,
	bandwidth Bandwidth,
) error {
	if !flags[i] {
		d.concealFrame(out, bandwidth)

		return nil
	}

	return d.decodeFrame(out, true, silkFrameNanoseconds, bandwidth, i == 0 || !flags[i-1], false)
}

// prepareFECSideChannel creates the side channel on a mono -> stereo switch,
// as decodeStereo does, then sets its rate like the mid channel's.
func (d *Decoder) prepareFECSideChannel(bandwidth Bandwidth) {
	if d.sideDecoder == nil {
		d.sideDecoder = newChannelDecoder()
	}
	if !d.wasStereo {
		d.previousStereoWeights = [2]int32{}
		d.fixedStereoPredQ13 = [2]int32{}
		d.fixedStereoSide = [2]int16{}
		d.sideDecoder = newChannelDecoder()
		d.resetSideDecoderPrediction()
		d.previousDecodeOnlyMid = false
	}
	d.sideDecoder.resetPredictionForBandwidthChange(bandwidth)
}

//nolint:cyclop // Mirrors the per-frame LBRR branches of silk_Decode().
func (d *Decoder) decodeFECStereo(
	out []float32,
	midFlags []bool,
	sideFlags []bool,
	frameSampleCount int,
	silkFrameNanoseconds int,
	bandwidth Bandwidth,
	outputStereo bool,
) error {
	mid, side := d.stereoScratchBuffers(frameSampleCount)
	for i := range midFlags {
		w0Q13, w1Q13 := d.previousStereoWeights[0], d.previousStereoWeights[1]
		midOnly := false
		if midFlags[i] {
			w0Q13, w1Q13 = d.decodeStereoPredictionWeights()
			// The mid-only flag is coded only when the side has no LBRR frame.
			midOnly = !sideFlags[i] && d.decodeMidOnlyFlag()
		}
		// dec_API.c decides whether to run the side channel from the previous
		// frame's mid-only flag, unless this frame carries side LBRR data.
		hasSide := !d.previousDecodeOnlyMid || sideFlags[i]
		if !midOnly && d.previousDecodeOnlyMid {
			d.resetSideDecoderPrediction()
		}

		if err := d.decodeFECFrame(mid, midFlags, i, silkFrameNanoseconds, bandwidth); err != nil {
			return err
		}
		if hasSide {
			d.sideDecoder.rangeDecoder = d.rangeDecoder
			if err := d.sideDecoder.decodeFECFrame(side, sideFlags, i, silkFrameNanoseconds, bandwidth); err != nil {
				return err
			}
			d.rangeDecoder = d.sideDecoder.rangeDecoder
		} else {
			clear(side)
		}

		d.writeStereoFrame(out, mid, side, i, frameSampleCount, w0Q13, w1Q13, bandwidth, outputStereo)
		d.previousDecodeOnlyMid = midOnly
	}
	d.finishStereoOutput(out, frameSampleCount, len(midFlags), outputStereo)

	return nil
}
