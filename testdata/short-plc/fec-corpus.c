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
 * the last decoded packet was CELT. Profile 14 has a stereo encoder send mono
 * packets first, so FEC meets the first stereo packet; profile 15 switches
 * SILK bandwidth and profile 16 the frame duration (20/10 ms) right after
 * FEC calls; profiles 17 and 18 start with FEC. */
#include <stdio.h>
#include <stdlib.h>
#include <math.h>
#include <string.h>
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
    int alt_bandwidth, alt_ms; /* if set, used on steps 4-7 and 12-15 */
    int mid_bandwidth;         /* if set, used on steps 8-11 */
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
    /* NB, WB, MB, WB around FEC calls. */
    {SILK,  OPUS_BANDWIDTH_NARROWBAND,    20,0,0,0,0,"DDDFDDDFDDDFDLFD",OPUS_BANDWIDTH_WIDEBAND,0,OPUS_BANDWIDTH_MEDIUMBAND},
    /* 20, 10, 20, 10 ms around FEC calls. */
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      20,0,0,0,0,"DDDDFDDDFDDDFDDD",0,10,0},
    /* FEC as the first call. */
    {SILK,  OPUS_BANDWIDTH_WIDEBAND,      20,0,0,0,0,"FDDFDLFDDFDFDDDD"},
    {HYBRID,OPUS_BANDWIDTH_FULLBAND,      20,0,0,0,0,"FDDFDLFDDFDFDDDD"},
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

static int alternate(int step) { return (step>=4 && step<=7) || step>=12; }

static int step_ms(const struct profile *p, int step) {
    return p->alt_ms && alternate(step) ? p->alt_ms : p->ms;
}

static int step_bandwidth(const struct profile *p, int step) {
    if (p->alt_bandwidth && alternate(step)) return p->alt_bandwidth;
    if (p->mid_bandwidth && step>=8 && step<=11) return p->mid_bandwidth;
    return p->bandwidth;
}

static void run(int index, int encChannels, int decChannels, int rate) {
    const struct profile *p=&profiles[index];
    int error, position=0;
    unsigned char packets[STEPS][1275]; int sizes[STEPS];
    /* The SILK encoder changes bandwidth gradually, so a bandwidth-switching
     * profile runs one encoder per bandwidth on the same signal and takes
     * each step's packet from the one for that step, as a receiver sees when
     * the sender switches abruptly. */
    int bandwidths[3]={p->bandwidth,p->alt_bandwidth,p->mid_bandwidth};
    int encoders=p->alt_bandwidth ? 3 : 1;
    OpusEncoder *enc[3];
    for (int e=0;e<encoders;e++) {
        enc[e]=encoder(p,encChannels);
        check(opus_encoder_ctl(enc[e],OPUS_SET_BANDWIDTH(bandwidths[e])));
    }
    for (int step=0;step<STEPS;step++) {
        int switched=p->switch_mode && step>=5 && step<=9;
        float input[2880*2];
        int frame=48*step_ms(p,step);
        for (int i=0;i<frame;i++) for (int ch=0;ch<encChannels;ch++)
            input[i*encChannels+ch]=sample(p,position+i,ch);
        position+=frame;
        for (int e=0;e<encoders;e++) {
            unsigned char packet[1275];
            check(opus_encoder_ctl(enc[e],FORCE_MODE,switched ? p->switch_mode : p->mode));
            if (encoders==1)
                check(opus_encoder_ctl(enc[e],OPUS_SET_BANDWIDTH(switched ? p->switch_bandwidth : p->bandwidth)));
            check(opus_encoder_ctl(enc[e],OPUS_SET_FORCE_CHANNELS(step<p->mono_until ? 1 : OPUS_AUTO)));
            int bytes=opus_encode_float(enc[e],input,frame,packet,1275); check(bytes);
            if (bandwidths[e]==step_bandwidth(p,step) || encoders==1) {
                memcpy(packets[step],packet,bytes);
                sizes[step]=bytes;
            }
        }
    }
    for (int e=0;e<encoders;e++) opus_encoder_destroy(enc[e]);

    OpusDecoder *dec=opus_decoder_create(rate,decChannels,&error); check(error);
    printf("{\"profile\":%d,\"encoderChannels\":%d,\"channels\":%d,\"rate\":%d,\"steps\":[",
        index,encChannels,decChannels,rate);
    int first=1;
    for (int step=0;step<STEPS;step++) {
        char action=p->plan[step];
        if (action=='-') continue;
        opus_int16 out[2880*2*2];
        int duration=rate*step_ms(p,step)/1000;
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

/* Fixed packet sequences, each packet decoded with decode_fec. The first
 * changes SILK bandwidth (NB, WB, NB) around FEC calls whose packets carry no
 * LBRR for the new rate, which conceals right after the rate reset. */
static const unsigned char raw_packets[][3]={{0x08,0x59,0x00},{0x48,0x00,0x00},{0x08,0x40,0x00}};
#define RAW_PACKETS ((int)(sizeof(raw_packets)/sizeof(raw_packets[0])))

static void run_raw(int channels, int rate) {
    int error;
    OpusDecoder *dec=opus_decoder_create(rate,channels,&error); check(error);
    printf("{\"channels\":%d,\"rate\":%d,\"steps\":[",channels,rate);
    for (int i=0;i<RAW_PACKETS;i++) {
        static opus_int16 out[960*2];
        int samples=rate/50;
        int n=opus_decode(dec,raw_packets[i],sizeof(raw_packets[i]),out,samples,1); check(n);
        opus_uint32 range; check(opus_decoder_ctl(dec,OPUS_GET_FINAL_RANGE(&range)));
        printf("%s{\"packet\":\"",i?",":"");
        print_packet(raw_packets[i],sizeof(raw_packets[i]));
        printf("\",\"samples\":%d,\"range\":%u,\"hash\":\"%016llx\"}",n,range,
            (unsigned long long)fnv1a(out,n*channels));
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
    printf("],\"raw\":[");
    first=1;
    for (int channels=1;channels<=2;channels++) for (int r=0;r<5;r++) {
        if (!first) putchar(',');
        first=0;
        run_raw(channels,rates[r]);
    }
    puts("]}");
    return 0;
}
