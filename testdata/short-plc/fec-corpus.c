/* SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
 * SPDX-License-Identifier: MIT */
/* Generic pinned libopus, -O2 -ffp-contract=off; see EXACTNESS.md.
 *
 * In-band FEC (SILK LBRR) reference: each case encodes a speech-like signal
 * with FEC enabled, then decodes it with a fixed loss plan. A loss is
 * recovered with decode_fec from the next packet ('F'), concealed when the
 * next packet is lost too ('L'), or, for two consecutive losses, recovered by
 * one decode_fec call covering both ('W'); '-' skips a step.
 *
 * Plans avoid paths where Pion's ordinary decoding still differs from this
 * reference, independent of FEC: 10 ms SILK/Hybrid and 40 ms Hybrid
 * concealment, decoding 1-byte DTX packets, CELT after two losses following
 * SILK->CELT redundancy, and SILK directly after CELT. The CELT-switch
 * profile therefore stops at its second FEC step, which must conceal because
 * the last decoded packet was CELT. The last profile has a stereo encoder
 * send mono packets first, so FEC meets the first stereo packet. */
#include <stdio.h>
#include <stdlib.h>
#include <math.h>
#include "opus.h"

#define STEPS 16
#define FORCE_MODE 11002
#define SILK 1000
#define HYBRID 1001
#define CELT 1002

static void check(int result) {
    if (result<0) { fprintf(stderr,"%s\n",opus_strerror(result)); exit(1); }
}

struct profile {
    int mode, bandwidth, ms, dtx;
    int mono_until; /* force mono packets before this step */
    int switch_mode, switch_bandwidth; /* mode used on steps 5-9, if set */
    const char *plan;
};

static const struct profile profiles[]={
    {SILK,  OPUS_BANDWIDTH_NARROWBAND,    20,0,0,0,0,"DDDFDLFDDFDFDDDD"},
    {SILK,  OPUS_BANDWIDTH_MEDIUMBAND,    20,0,0,0,0,"DDDFDLFDDFDFDDDD"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      20,0,0,0,0,"DDDFDLFDDFDFDDDD"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      10,0,0,0,0,"DDDFDDFDDFDFDDDD"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      40,0,0,0,0,"DDDFDLFDDFDFDDDD"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      60,0,0,0,0,"DDDFDLFDDFDFDDDD"},
    {HYBRID,OPUS_BANDWIDTH_SUPERWIDEBAND, 20,0,0,0,0,"DDDFDLFDDFDFDDDD"},
    {HYBRID,OPUS_BANDWIDTH_FULLBAND,      20,0,0,0,0,"DDDFDLFDDFDFDDDD"},
    {HYBRID,OPUS_BANDWIDTH_FULLBAND,      10,0,0,0,0,"DDDFDDFDDFDFDDDD"},
    {HYBRID,OPUS_BANDWIDTH_FULLBAND,      40,0,0,0,0,"DDDFDDFDDFDFDDDD"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      20,0,0,0,0,"DDDW-DDFDLFDFDDD"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      20,1,0,0,0,"DDDFDDDDDDDF----"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      20,0,0,CELT,OPUS_BANDWIDTH_FULLBAND,"DDDDDDFDDF------"},
    {HYBRID,OPUS_BANDWIDTH_FULLBAND,      20,0,0,SILK,OPUS_BANDWIDTH_WIDEBAND,"DDDFDLFDDFDFDDDD"},
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      20,0,5,0,0,"DDDDFDLFDFDDDDDD"},
};
#define PROFILES ((int)(sizeof(profiles)/sizeof(profiles[0])))

/* Voiced, speech-like input: a gliding harmonic series under a syllable
 * envelope, so the SILK VAD marks frames active and LBRR is sent. The second
 * channel follows the first except on some steps, giving both side-coded and
 * mid-only stereo frames. DTX profiles go silent after the first step. */
static float sample(const struct profile *p, int position, int channel) {
    if (p->dtx && position>=960) return 0.f;
    double t=position/48000.0;
    double f0=130.0+35.0*sin(2*M_PI*0.7*t)+channel*7.0*((position/960)%3==1);
    double phase=2*M_PI*f0*t, v=0;
    for (int h=1;h<=12;h++) v+=sin(h*phase+0.3*h)/(h*h*0.35+1.0);
    double envelope=0.35+0.65*pow(sin(2*M_PI*2.3*t+0.4),2);
    unsigned noise=(unsigned)position*1103515245u+12345u+channel*977u;
    return (float)(0.18*envelope*v+0.002*(((int)(noise>>16)&1023)-512)/512.0);
}

static OpusEncoder *encoder(const struct profile *p, int channels) {
    int error;
    OpusEncoder *enc=opus_encoder_create(48000,channels,OPUS_APPLICATION_VOIP,&error);
    check(error);
    check(opus_encoder_ctl(enc,OPUS_SET_INBAND_FEC(1)));
    check(opus_encoder_ctl(enc,OPUS_SET_PACKET_LOSS_PERC(25)));
    check(opus_encoder_ctl(enc,OPUS_SET_BITRATE((p->mode==HYBRID ? 40000 : 28000)*channels)));
    check(opus_encoder_ctl(enc,OPUS_SET_DTX(p->dtx)));
    check(opus_encoder_ctl(enc,OPUS_SET_COMPLEXITY(10)));
    return enc;
}

/* FNV-1a 64 over the little-endian int16 PCM. */
static unsigned long long fnv1a(const opus_int16 *pcm, int count) {
    unsigned long long hash=0xcbf29ce484222325ull;
    for (int i=0;i<count;i++) {
        unsigned short v=(unsigned short)pcm[i];
        hash=(hash^(v&0xff))*0x100000001b3ull;
        hash=(hash^(v>>8))*0x100000001b3ull;
    }
    return hash;
}

static void print_packet(const unsigned char *packet, int bytes) {
    for (int i=0;i<bytes;i++) printf("%02x",packet[i]);
}

static void run(int index, int encChannels, int decChannels, int rate) {
    const struct profile *p=&profiles[index];
    int error, frame=48*p->ms;
    unsigned char packets[STEPS][1275]; int sizes[STEPS];
    OpusEncoder *enc=encoder(p,encChannels);
    for (int step=0;step<STEPS;step++) {
        int switched=p->switch_mode && step>=5 && step<=9;
        check(opus_encoder_ctl(enc,FORCE_MODE,switched ? p->switch_mode : p->mode));
        check(opus_encoder_ctl(enc,OPUS_SET_BANDWIDTH(switched ? p->switch_bandwidth : p->bandwidth)));
        check(opus_encoder_ctl(enc,OPUS_SET_FORCE_CHANNELS(step<p->mono_until ? 1 : OPUS_AUTO)));
        float input[2880*2];
        for (int i=0;i<frame;i++) for (int ch=0;ch<encChannels;ch++)
            input[i*encChannels+ch]=sample(p,step*frame+i,ch);
        sizes[step]=opus_encode_float(enc,input,frame,packets[step],1275); check(sizes[step]);
    }
    opus_encoder_destroy(enc);

    OpusDecoder *dec=opus_decoder_create(rate,decChannels,&error); check(error);
    int duration=rate*p->ms/1000;
    printf("{\"profile\":%d,\"encoderChannels\":%d,\"channels\":%d,\"rate\":%d,\"steps\":[",
        index,encChannels,decChannels,rate);
    int first=1;
    for (int step=0;step<STEPS;step++) {
        char action=p->plan[step];
        if (action=='-') continue;
        opus_int16 out[2880*2*2];
        const unsigned char *data=NULL; int bytes=0, fec=0, samples=duration;
        switch (action) {
        case 'D': data=packets[step]; bytes=sizes[step]; break;
        case 'L': break;
        case 'F': data=packets[step+1]; bytes=sizes[step+1]; fec=1; break;
        case 'W': data=packets[step+2]; bytes=sizes[step+2]; fec=1; samples=2*duration; break;
        default: exit(4);
        }
        int n=opus_decode(dec,data,bytes,out,samples,fec); check(n);
        if (n!=samples) { fprintf(stderr,"profile %d step %d: %d samples\n",index,step,n); exit(3); }
        opus_uint32 range; check(opus_decoder_ctl(dec,OPUS_GET_FINAL_RANGE(&range)));
        printf("%s{\"action\":\"%c\",\"packet\":\"",first?"":",",action);
        first=0;
        print_packet(data,bytes);
        printf("\",\"lbrr\":%s,\"samples\":%d,\"range\":%u,\"hash\":\"%016llx\",\"pcm\":[",
            data && opus_packet_has_lbrr(data,bytes)>0 ? "true" : "false",n,range,
            (unsigned long long)fnv1a(out,n*decChannels));
        /* Full PCM only where FEC ran; the hash covers every step. */
        if (fec) for (int i=0;i<n*decChannels;i++) printf("%s%d",i?",":"",out[i]);
        printf("]}");
    }
    printf("]}");
    opus_decoder_destroy(dec);
}

int main(void) {
    int rates[]={8000,12000,16000,24000,48000}, first=1;
    printf("{\"pin\":\"22244de5a79bd1d6d623c32e72bf1954b56235be\",\"cases\":[");
    for (int profile=0;profile<PROFILES;profile++)
        for (int enc=1;enc<=2;enc++) for (int dec=1;dec<=2;dec++) for (int r=0;r<5;r++) {
            if (!first) putchar(',');
            first=0;
            run(profile,enc,dec,rates[r]);
        }
    puts("]}");
    return 0;
}
