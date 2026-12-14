// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build go1.18

package opus

import (
	"bytes"
	_ "embed"
	"errors"
	"io"
	"testing"

	"github.com/pion/opus/pkg/oggreader"
)

func FuzzDecoder(f *testing.F) {
	f.Add([]byte{})
	f.Add(tinyogg)

	f.Fuzz(func(_ *testing.T, data []byte) {
		var out [1920]byte

		ogg, _, err := oggreader.NewWith(bytes.NewReader(data))
		if err != nil {
			return
		}

		decoder := NewDecoder()
		for {
			segments, _, err := ogg.ParseNextPage()
			if errors.Is(err, io.EOF) {
				break
			} else if len(segments) > 0 && bytes.HasPrefix(segments[0], []byte("OpusTags")) {
				continue
			}
			if err != nil {
				return
			}

			for i := range segments {
				if _, _, err = decoder.Decode(segments[i], out[:]); err != nil {
					return
				}
			}
		}
	})
}

// FuzzDecoderCallSequence drives one decoder with an arbitrary mix of
// DecodeToInt16, DecodeFEC and DecodePLC calls on arbitrary packets, the way
// a receiver does after losses and switches. The first byte picks the output
// rate and channels; each call is an op byte, a length byte and the packet.
func FuzzDecoderCallSequence(f *testing.F) {
	// 48 kHz mono, 20 ms FEC calls on SILK NB, WB and NB again, without LBRR
	// for the new rate.
	f.Add([]byte{0x08, 0x71, 3, 0x08, 0x59, 0x00, 0x71, 3, 0x48, 0x00, 0x00, 0x71, 3, 0x08, 0x40, 0x00})
	f.Add([]byte{0x05, 0x00, 3, 0x48, 0x00, 0x00, 0x12, 0, 0x01, 1, 0x40, 0x22, 0})

	rates := [...]int{8000, 12000, 16000, 24000, 48000}
	f.Fuzz(func(_ *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		rate, channels := rates[int(data[0]>>1)%len(rates)], 1+int(data[0]&1)
		decoder, err := NewDecoderWithOutput(rate, channels)
		if err != nil {
			return
		}
		out := make([]int16, rate*120/1000*channels)
		data = data[1:]
		for len(data) >= 2 {
			op, length := data[0], int(data[1])
			data = data[2:]
			length = min(length, len(data))
			packet := data[:length]
			data = data[length:]
			// Durations of 2.5 to 40 ms.
			samples := rate / 400 * (1 + int(op>>4)) * channels
			switch op & 0x3 {
			case 0:
				_, _ = decoder.DecodeToInt16(packet, out)
			case 1:
				_ = decoder.DecodeFEC(packet, out[:samples])
			default:
				_ = decoder.DecodePLC(out[:samples])
			}
		}
	})
}
