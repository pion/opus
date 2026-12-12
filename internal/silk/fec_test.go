// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package silk

import (
	"testing"

	"github.com/pion/opus/internal/rangecoding"
	"github.com/stretchr/testify/assert"
)

func TestDecodeFECWithRangeToChannelsValidation(t *testing.T) {
	decoder := NewDecoder()
	out := make([]float32, 320)
	assert.ErrorIs(t, decoder.DecodeFECWithRangeToChannels(nil, out, false, 1, nanoseconds20Ms, BandwidthWideband),
		errOutBufferTooSmall)

	var rangeDecoder rangecoding.Decoder
	rangeDecoder.Init([]byte{0, 0, 0, 0})
	assert.ErrorIs(t, decoder.DecodeFECWithRangeToChannels(&rangeDecoder, out, false, 1, 1, BandwidthWideband),
		errUnsupportedSilkFrameDuration)
	assert.ErrorIs(t, decoder.DecodeFECWithRangeToChannels(&rangeDecoder, out[:10], false, 1, nanoseconds20Ms, BandwidthWideband),
		errOutBufferTooSmall)
}
