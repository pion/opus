/* SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
 * SPDX-License-Identifier: MIT */
#include <stdio.h>
#include <stdlib.h>
#include "opus.h"

static void check(int result) {
    if (result < 0) {
        fprintf(stderr, "%s\n", opus_strerror(result));
        exit(1);
    }
}

/* Encoder requests: SILK, Hybrid, mono Hybrid, wideband CELT or fullband CELT.
 * Lowercase c requests a 2.5 ms fullband CELT frame, M mediumband SILK.
 * The first CELT request can produce a transition packet in the old mode. */
static void run(const char *modes, int loss_start, int losses, int channels, int rate) {
    int error;
    OpusEncoder *enc = opus_encoder_create(48000, channels, OPUS_APPLICATION_AUDIO, &error);
    check(error);
    OpusDecoder *dec = opus_decoder_create(rate, channels, &error);
    check(error);
    check(opus_encoder_ctl(enc, OPUS_SET_BITRATE(64000 * channels)));
    check(opus_encoder_ctl(enc, OPUS_SET_VBR(0)));
    printf("{\"rate\":%d,\"channels\":%d,\"steps\":[", rate, channels);
    int position = 0;
    for (int step = 0; modes[step]; step++) {
        char mode = modes[step];
        int frame = mode == 'c' ? 120 : 960;
        int wide = mode == 'S' || mode == 'W';
        int lost = step >= loss_start && step < loss_start + losses;
        /* OPUS_SET_FORCE_MODE from the pinned src/opus_private.h. */
        check(opus_encoder_ctl(enc, 11002, mode == 'S' || mode == 'M' ? 1000 : mode == 'H' || mode == 'h' ? 1001 : 1002));
        check(opus_encoder_ctl(enc, OPUS_SET_FORCE_CHANNELS(mode == 'h' ? 1 : OPUS_AUTO)));
        check(opus_encoder_ctl(enc, OPUS_SET_BANDWIDTH(mode == 'M' ? OPUS_BANDWIDTH_MEDIUMBAND
                                                       : wide ? OPUS_BANDWIDTH_WIDEBAND : OPUS_BANDWIDTH_FULLBAND)));
        opus_int16 input[1920], output[1920];
        unsigned char packet[1275];
        for (int i = 0; i < frame; i++) {
            for (int ch = 0; ch < channels; ch++) {
                input[i * channels + ch] = ((position + i) % (120 + 31 * ch) - 60) * 70;
            }
        }
        position += frame;
        int bytes = opus_encode(enc, input, frame, packet, sizeof(packet));
        check(bytes);
        int n = opus_decode(dec, lost ? NULL : packet, lost ? 0 : bytes, output, rate / 50, 0);
        check(n);
        opus_uint32 range;
        check(opus_decoder_ctl(dec, OPUS_GET_FINAL_RANGE(&range)));
        printf("%s{\"packet\":\"", step ? "," : "");
        if (!lost) for (int i = 0; i < bytes; i++) printf("%02x", packet[i]);
        printf("\",\"samples\":%d,\"range\":%u,\"pcm\":[", n, range);
        for (int i = 0; i < n * channels; i++) printf("%s%d", i ? "," : "", output[i]);
        printf("]}");
    }
    printf("]}");
    opus_decoder_destroy(dec);
    opus_encoder_destroy(enc);
}

int main(void) {
    printf("{\"pin\":\"22244de5a79bd1d6d623c32e72bf1954b56235be\",\"cases\":[");
    run("SSWWSSS", 3, 1, 1, 48000);
    putchar(',');
    run("HHSWWW", 2, 1, 2, 48000);
    putchar(',');
    run("SSWWWSS", 2, 3, 1, 48000);
    putchar(',');
    run("SSWWCHH", 2, 3, 1, 48000);
    putchar(',');
    run("SSWSS", 0, 0, 1, 48000);
    putchar(',');
    run("CCCHH", 0, 0, 1, 48000);
    putchar(',');
    run("SSSWWWSS", 0, 0, 1, 8000);
    putchar(',');
    run("SSSWWWSS", 0, 0, 2, 8000);
    putchar(',');
    run("HHHhhh", 0, 0, 2, 48000);
    putchar(',');
    run("SSWWW", 2, 1, 1, 48000);
    putchar(',');
    run("HHCCC", 2, 1, 2, 48000);
    putchar(',');
    run("SSWSSS", 3, 1, 1, 48000);
    putchar(',');
    run("SSWHHH", 3, 1, 1, 48000);
    putchar(',');
    run("SScc", 0, 0, 1, 48000);
    putchar(',');
    run("HHcc", 0, 0, 1, 48000);
    putchar(',');
    run("HHCCMMHH", 0, 0, 1, 48000);
    putchar(',');
    run("MMWWWMM", 3, 1, 1, 48000);
    putchar(',');
    run("MMWWWMM", 3, 1, 2, 12000);
    putchar(',');
    run("MMWWWWWMMM", 3, 5, 1, 48000);
    puts("]}");
    return 0;
}
