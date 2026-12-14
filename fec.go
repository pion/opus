// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package opus

import "fmt"

// DecodeFEC recovers one missing packet from the in-band forward error
// correction (SILK low-bitrate redundancy, RFC 6716 Section 4.2.4) carried
// by the packet that followed it, into signed 16-bit PCM. Call it when a
// packet was lost and the next one has arrived, passing that next packet as
// in; then decode the next packet as usual with DecodeToInt16.
//
// The output length counts interleaved samples at the configured output
// rate and channel count, must be a multiple of 2.5 ms, and gives the
// duration of the missing audio. Only the last packet-frame duration of it
// can come from FEC; anything before that is concealed as by DecodePLC. When
// in carries no FEC (CELT-only packets, a previous CELT-only packet, an
// encoder that did not send LBRR, or a frame longer than the output), the
// whole output is concealed. This matches libopus opus_decode() with
// decode_fec set.
//
// The concealed parts are limited to the durations DecodePLC accepts, so not
// every multiple of 2.5 ms works: after a 20 ms SILK packet, for example, a
// 30 ms output with a 10 ms FEC frame needs 20 ms of concealment and works,
// while a 10 ms output with a 20 ms FEC frame needs 10 ms and does not.
// Unsupported lengths return an error and leave the output and decoder
// unchanged.
func (d *Decoder) DecodeFEC(in []byte, out []int16) error {
	d.floatBuffer = resizeFloat32Buffer(&d.floatBuffer, len(out))
	if err := d.decodeFECToFloat32(in, d.floatBuffer); err != nil {
		return err
	}
	// Like the concealment path, libopus returns FEC audio before soft clipping.
	float32ToInt16(d.floatBuffer, out, len(out))

	return nil
}

//nolint:cyclop // Mirrors the decode_fec branch of opus_decode_native.
func (d *Decoder) decodeFECToFloat32(in []byte, out []float32) error {
	switch {
	case d.sampleRate == 0:
		return errInvalidSampleRate
	case d.channels == 0:
		return errInvalidChannelCount
	}
	frameSize := len(out) / d.channels
	if frameSize == 0 || len(out)%d.channels != 0 || frameSize%(d.sampleRate/400) != 0 {
		return errInvalidFECFrameSize
	}
	if len(in) == 0 {
		return d.decodePLCToFloat32(out)
	}

	tocHeader := tableOfContentsHeader(in[0])
	cfg := tocHeader.configuration()
	firstFrame, err := d.firstPacketFrame(in, tocHeader)
	if err != nil {
		return err
	}
	mode := cfg.mode()
	packetFrameSize := int(int64(d.sampleRate) * int64(cfg.frameDuration().nanoseconds()) / 1000000000)
	if frameSize < packetFrameSize || mode == configurationModeCELTOnly ||
		d.lastPacketMode == configurationModeCELTOnly {
		return d.decodePLCToFloat32(out)
	}

	lead := (frameSize - packetFrameSize) * d.channels
	// Check every concealment duration before changing any state.
	if lead > 0 {
		if err = d.validatePLCOutput(lead); err != nil {
			return err
		}
	}
	if len(firstFrame) <= 1 {
		if err = d.validatePLCOutput(len(out) - lead); err != nil {
			return err
		}
	}
	if lead > 0 {
		if err = d.decodePLCToFloat32(out[:lead]); err != nil {
			return err
		}
	}
	d.lastPacketFrameSamples = packetFrameSize
	d.lastPacketMode = mode
	if len(firstFrame) <= 1 {
		// opus_decode_frame() conceals frames of at most one byte.
		return d.decodePLCToFloat32(out[lead:])
	}
	d.lastPacketBandwidth = cfg.bandwidth()
	d.lastPacketIsStereo = tocHeader.isStereo()

	bandwidth, decodedSampleRate, _, sampleCount, decodedChannelCount, err := d.decodePacket(in, d.silkBuffer, true)
	if err != nil {
		return err
	}
	_, err = d.finishDecodeToFloat32(out[lead:], bandwidth, decodedSampleRate, sampleCount, decodedChannelCount)

	return err
}

// firstPacketFrame validates the packet and returns its first frame, the
// only one that can carry redundancy for the audio before the packet.
func (d *Decoder) firstPacketFrame(in []byte, tocHeader tableOfContentsHeader) ([]byte, error) {
	if tocHeader.frameCode() == frameCodeOneFrame {
		if len(in[1:]) > maxOpusFrameSize {
			return nil, fmt.Errorf("%w: frame size %d exceeds %d", errMalformedPacket, len(in[1:]), maxOpusFrameSize)
		}

		return in[1:], nil
	}
	defer clear(d.packetFrames[:])
	frames, err := parsePacketFramesInto(in, tocHeader, d.packetFrames[:0])
	if err != nil {
		return nil, err
	}

	return frames[0], nil
}
