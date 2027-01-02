# Playback planner

How the server chooses a playback route for one file, for people changing
that code. The wire contract is in
[playback-protocol-v3.md](playback-protocol-v3.md).

## Candidates

`PlanPlaybackV3` (`internal/playback/candidate_planner_v3.go`) plans one file
for one request. It never looks at another version of the item; the start and
replan handlers in `internal/api/handlers/playback_v3.go` do that by calling it
again. It works in four steps:

1. **Facts.** Source checks, the server bitrate cap folded into the request,
   and what each delivery class can carry (`videoFacts` in
   `candidate_video_v3.go`).
2. **Candidates.** Every way the file could play, one option per dimension:
   route, video recipe, audio, delivery and HLS subtitle presentation.
   A combination the facts rule out is either not generated or rejected
   when it is checked.
3. **Sort.** `candidatePreferenceV3` orders the list.
4. **Select.** Candidates are checked from the top. The first viable one whose
   attempt key is not in `AttemptedKeys` wins, so a replan after a failure
   takes the next one. Plans are built in `candidate_routes_v3.go`.

## Preference rules, in order

1. The original file, then a copy remux, then an encode.
2. The video recipe: client DV7 to 8.1, client DV7 to HDR10, server DV7 to
   8.1, copy, DV8 base layer, client-managed range, server strip to HDR10,
   HEVC encode, H.264 encode.
3. Audio copied before converted.
4. Progressive before HLS.
5. On-demand subtitle renditions, then the pipeline rendition, then a sidecar.

## Special cases

Each one is commented where it is implemented.

- **Both remuxes lack AAC.** When both remux deliveries must convert the
  audio codec and neither pool offers AAC, planning refuses (retryable) before
  any remux or encode. The missing toolchain is the actionable cause.
- **The HLS remux lacks AAC.** When an HLS copy remux needed AAC that no HLS
  remux executor offers and no other copy route played, planning refuses
  (retryable) instead of encoding.
- **Audio-converting remux under a server cap.** The converted remux may not
  fit the cap, so an encode follows with its own decision reason, and without
  HLS it refuses `client_hls_unsupported`.
- **Failed HEVC encode.** Once the HEVC sidecar plan is attempted, every HEVC
  candidate is dropped and the H.264 encode follows.
- **Audio-only remux.** It has one audio recipe, fixed by the facts, so once it
  is attempted planning ends.
- **Server cap.** When the source must be encoded to fit the cap, only
  encoding candidates exist, and a refusal is renamed
  `bitrate_policy_unavailable`, keeping `retryable`.

When nothing is selected, a video file's refusal is the last route's: the
encode's `adaptation_exhausted`, or `adaptation_unavailable` when no encode was
a candidate. An audio-only file, which has no encode, ends with
`adaptation_exhausted`.

## Lazy lookups

`PlannerInputV3` carries lookups that can reach pooled nodes or run FFmpeg:
the delivery registries, the tone-map capabilities, the Dolby Vision RPU
probe, the subtitle-rendition checks and the cue index. Each runs at most once
per planning run (`memoizeLookupsV3`), and only when a candidate that needs it
is checked. A start that plays the original file asks none of them, with two
exceptions. For a Dolby Vision source, the strip's registries and the RPU probe
are asked before the original file, because the original plan carries the
`dolby_vision_strip_unsupported_by_source` warning. And when an automatic
quality reduction would need an encode, the planner asks whether one can run
(the HLS video registry, and the tone-map capabilities for an HDR source)
before it drops the reduction and plays the original. Each delivery asks its
own executor pool.

## Plan identity

A plan's ID and attempt key hash its delivery, stream, recipe, tracks,
subtitle mode, renditions, transformations and quirks. Finalize the identity
after all of those are set, and again after any later change, as the subtitle
renditions do. The order of appends to `Transformations`, `AppliedQuirks` and
`DegradationWarnings` is part of the output and of the committed fixtures.

## Refusals

Handlers decide what to try after a refusal from `PlannerResultV3` methods
in `internal/playback/plan_refusal_v3.go`, not from reason strings:
`AnotherVersionMayPlay()`, `SubtitleRefusal()`, `ToneMapDependentRefusal()`,
and the `SettingsDependentRefusal` field. A new refusal, or a change to which
reason a cause reports, must keep those answers right.

## Rockchip execution

The `rkmpp` backend provides opt-in local-server hardware acceleration related to
[upstream idea #4028](https://github.com/Silo-Server/silo-server/discussions/4028).
Automatic detection preserves the existing backend precedence and considers
RKMPP after NVENC, QSV and VAAPI. Verified progressive 4:2:0 AVC 8-bit and HEVC
Main/Main10 sources decode to DRM PRIME frames, scale/convert through
`scale_rkrga`, and encode with `h264_rkmpp` or `hevc_rkmpp`. Unknown profiles,
interlaced sources and subtitle burn-in use CPU decoding and filtering with MPP
encoding. Real launches sample the first decoded frame and stream display
matrices: rotated or unverified samples use CPU decoding to preserve autorotation.
Later dynamic orientation changes are not covered by that first-frame check.
SDR does not require Mali OpenCL. A configured render-device path is not an MPP
selector: MPP opens its service device itself.

The shared streaming and prepared-file builders use the same backend switches.
Target encoders must pass real smoke encodes. A failed SDR decoder/RGA generation
can retry with CPU decoding and MPP encoding, then full software. An MPP encoder
failure goes directly to full software, including a midstream failure after CPU
decoding is already selected. Source-ineligible MPP HDR capabilities are removed
before playback/download mode selection, preserving available software and other
hardware backends. Retain libx264 and libx265 for planner
admission and recovery. MPP uses capped VBR rather than preset/CRF controls; an
uncapped target reuses the conservative resolution-based bitrate defaults.

Hardware HDR requires a separate capable Silo FFmpeg build, RGA and Mali OpenCL.
The capability registry advertises only independently successful limited-range
BT.2020 PQ and HLG conversions: HEVC Main10 decode, RGA P010, OpenCL read mapping,
`silo_tonemap_opencl` at high quality, reverse write mapping to MPP, and H.264
encode. Listings alone grant no capability. Dolby Vision reshaping, full-range
PQ, BT.709 HLG, CPU uploads and HDR subtitle burn-in are unverified and are not
admitted on this route. Unsupported hardware HDR recipes fail explicitly so the
owner can replan a complete software recipe when policy permits. A running
hardware HDR failure never drops conversion while still tagging output as SDR.
Software HDR retains CPU encoding.

The admin backend picker and per-node override accept Rockchip MPP without a
DRM render-device selector. Automatic detection considers MPP after NVENC, QSV
and VAAPI only when the host has an accessible MPP service and Rockchip identity,
and the encoder smoke test passes. SDR detection needs no Mali OpenCL.
RKNN/NPU inference and MPP device balancing are not included. Cluster workers
inherit the global setting unless overridden;
test each worker's probes and fallback before enabling it. A full Linux ARM64
server image built on a Mac and ran isolated HTTP API-to-media tests on Orange Pi 5:
fresh setup, synthetic library scan, forced SDR/PQ/HLG H.264 HLS plans,
authenticated manifest/segment reads, strict media decoding and session stop.
Logs confirmed MPP decode/RGA/encode and Mali OpenCL HDR, with no software fallback.
The normal omnibus image was also built with the real frontend and the new
FFmpeg embedded at build time. Automatic detection selected RKMPP and synthetic
SDR/PQ/HLG HTTP playback passed. A real 4K HEVC Main10 sample timed out in the
hardware HDR path and recovered to valid software HLS; hardware real-title HDR
performance is therefore not established. A bounded decode/RGA test was fast,
while both generic and Silo OpenCL tone mapping were slow on that sample.
The live deployment was unchanged. This does not establish native-client UI,
full-movie stability, other Rockchip models or absolute color accuracy.
