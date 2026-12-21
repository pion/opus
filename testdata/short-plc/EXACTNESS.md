<!-- SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly> -->
<!-- SPDX-License-Identifier: MIT -->

# Exactness scope and review regressions

The reference is generic floating-point libopus at
`22244de5a79bd1d6d623c32e72bf1954b56235be`, with float approximations enabled,
intrinsics/RTCD and neural PLC/DRED disabled, and phase inversion enabled.
Passing RFC conformance is a separate, tolerance-based interoperability check;
it does not prove bit-exact output for every packet or state transition.

`TestSoftClipLibopusReference` compares every float32 output bit and the carried
clipping memory across 128 consecutive frames for each of mono and stereo.
Inputs include overshoot, alternating signs, peaks spanning frame boundaries,
and values outside the clipping curve's domain. This catches ARM64 fused
multiply-add differences which the range/continuity tests cannot detect.
The test runs without race instrumentation on Ubuntu and native macOS/ARM64.

Reproduce `softclip-reference.json.gz` from a clean reference checkout at the
pin above, configured with `CFLAGS='-O2 -ffp-contract=off'` and the profile above:

```sh
cc -O2 -ffp-contract=off -Iinclude /path/to/softclip-reference.c .libs/libopus.a -lm -o /tmp/softclip-reference
/tmp/softclip-reference | gzip -n > /path/to/softclip-reference.json.gz
```

## PLC review corpus

`TestDecoderReviewReference` adds 120 sequences, each with 12 steps: 1,440
decode steps including 480 loss requests. Every sequence is checked at all five
API output rates (8/12/16/24/48 kHz), in mono and stereo. Output sample count,
final range and every int16 PCM sample must match the pinned reference.

API output rate is independent of encoded bandwidth. The received packet TOC
is checked for the expected mode and bandwidth; this corpus covers:

| Profiles | Encoded mode/bandwidth | Additional state coverage |
| --- | --- | --- |
| 0-2 | SILK NB, MB, WB | Received, single/repeated loss, recovery |
| 3-4 | Hybrid SWB, FB | Received, single/repeated loss, recovery |
| 5-8 | CELT NB, WB, SWB, FB | Received, single/repeated loss, recovery |
| 9-10 | SILK NB -> MB -> WB and reverse | Internal-rate changes, including directly after loss |
| 11 | CELT FB with over-range input | Clipped packet -> loss -> recovery; nonzero clipping memory preserved |

All steps in this supplemental corpus are 20 ms. The existing 1,300-scenario
corpus separately covers the documented duration, channel-conversion and forced
transition cases; it alone is not evidence for all internal bandwidths.
The supplemental corpus uses fresh encoders at SILK rate changes but keeps the
decoder continuous. It does not exercise arbitrary mode/redundancy transitions.
Focused SILK tests additionally check the low-gain LTP signed-16-bit multiply
and retained CNG/PLC history on internal-rate changes.

Regenerate from the same clean reference checkout and configuration:

```sh
cc -O2 -ffp-contract=off -Iinclude /path/to/review-corpus.c .libs/libopus.a -lm -o /tmp/review-corpus
/tmp/review-corpus | gzip -n > /path/to/review-corpus.json.gz
```

Compressed fixture SHA-256:
`31a856bf22ca4f61c9502ba0eadf44b4ecd9f3c2b459b1d6648850cd86936509`.
The dedicated quality workflow runs both strict corpora without race
instrumentation on Ubuntu and native macOS/ARM64; the supplemental regression
test also remains in the ordinary race suite.

## In-band FEC corpus

`TestDecodeFECReference` checks `DecodeFEC` against
`opus_decode(..., decode_fec=1)`. `fec-corpus.c` encodes a speech-like
signal with in-band FEC on (25% expected loss) in 19 profiles: SILK NB/MB/WB
at 10, 20, 40 and 60 ms; Hybrid SWB/FB at 10, 20 and 40 ms (the 40 ms
packets carry two frames, and only the first can hold FEC); one FEC call
covering two lost 20 ms packets, which conceals the first and recovers the
second; DTX, ending with FEC from a 1-byte packet; SILK/CELT switching,
where FEC must conceal both when the next packet is CELT and when the last
decoded packet was; Hybrid/SILK switching; a stream switching from mono to
stereo packets, so FEC meets the first stereo packet; SILK bandwidth
switching NB/WB/MB/WB right at FEC calls (one encoder per bandwidth, packets
taken from the one for each step, as a receiver sees an abrupt switch);
frame duration switching 20/10 ms at FEC calls; and FEC as the first call,
for SILK and Hybrid. Each profile runs mono and stereo encodes into mono and
stereo decoders at all five API rates: 380 cases, 1,440 FEC calls, 1,270 of
them on packets with LBRR data.

It also decodes a fixed packet sequence with FEC at every rate, mono and
stereo: SILK NB, WB and NB again, where the FEC packets carry no LBRR for the
new rate, so the decoder conceals right after resetting for it.

Every step must match sample count and final range. Full int16 PCM is stored
for FEC steps; other steps store an FNV-1a 64 hash of their little-endian
int16 PCM, to keep the fixture small. Regenerate from the same clean
reference checkout and configuration:

```sh
cc -O2 -ffp-contract=off -Iinclude /path/to/fec-corpus.c .libs/libopus.a -lm -o /tmp/fec-corpus
/tmp/fec-corpus | gzip -n > /path/to/fec-corpus.json.gz
```

Compressed fixture SHA-256:
`788829683098342b4fe3e6c6d5267afb987f580448ea6a700dbb30ebd29dd173`.

The loss plans avoid ordinary-decoder paths that do not match this reference
yet, whether or not FEC is used: `DecodePLC` rejects 10 ms SILK/Hybrid and
40 ms Hybrid durations; 1-byte DTX packets; CELT after two losses following
SILK-to-CELT redundancy; and SILK directly after CELT. The twelve cases that
decode a Hybrid stereo stream to mono at 24 or 48 kHz are skipped, because
that output diverges after any loss (and for 40 ms packets, without one).
These were found by replacing every FEC call with `DecodePLC` and comparing
with the same libopus sequence.

## Review boundaries

The ordinary decoder is reviewed in #247; PLC numerical/state corrections and
all PLC reference fixtures are reviewed in #250. Removing the unreachable SILK
floating-point fallback is a separate stacked cleanup, with no new codec
arithmetic, fixture changes or widened exactness claim. The corrected PLC PR
passes the same strict corpora before that cleanup is applied. Only #247 and
#250 require paired landing; the cleanup can be reviewed independently.

## PLC and transition redundancy

`TestDecodePLCRedundancyTransitions` covers the transition states discussed in
[#251](https://github.com/pion/opus/issues/251) against libopus 1.6.1 at 8, 12 and 48 kHz.
It compares every int16 sample and the final range through loss and recovery.
The encoder advances through lost packets too.

- Lose a CELT packet after SILK with trailing redundancy, then recover
  with a SILK packet carrying leading redundancy.
- Lose a packet in Hybrid, then fade out the previous CELT layer before
  decoding the SILK packet's trailing redundancy.
- Lose the switch to CELT and two more packets, then resume in SILK or
  Hybrid with leading redundancy. Two lossless controls exercise the same
  fade after trailing redundancy and after CELT.
- Switch from SILK to CELT and back without packet loss. Check mono and
  stereo output at 8 kHz for stale SILK resampler history.
- Switch a stereo Hybrid stream to mono while decoding to stereo, which
  feeds the stereo SILK resampler from mono SILK output.
- Lose the packet carrying the transition from SILK or Hybrid to CELT,
  then decode two CELT packets.
- After CELT PLC, resume in SILK or Hybrid without leading redundancy.
- Switch from SILK or Hybrid to two consecutive 2.5 ms CELT frames.
- Return to Hybrid after CELT and mediumband SILK, which must not reuse
  the old Hybrid resampler history.
- Lose a CELT packet after mediumband SILK with trailing CELT redundancy,
  then resume in CELT and switch back to SILK.
- Lose five CELT packets after mediumband SILK, then return directly to SILK.

Regenerate with the pinned build above.

```sh
cc -O2 -ffp-contract=off -Iinclude /path/to/transition-corpus.c .libs/libopus.a -lm -o /tmp/transition-corpus
/tmp/transition-corpus | gzip -n > /path/to/transition-corpus.json.gz
```

Compressed fixture SHA-256
`4e7de36dbec0305f8bb9d16dbbdf56a98ab25263fd57b0ee10a4935b9b7ecc2f`.

## Known exclusions

The transition corpus excludes packets containing empty frames.

The intermediate ordinary-decoder PR temporarily relaxes two legacy PLC
assertions. The PLC follow-up must land immediately afterwards to restore the
RMSE bound and exact pitch assertion. The intermediate bounds are compatibility
allowances, not evidence of PLC exactness.
