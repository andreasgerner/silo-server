package playback

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestRKMPPFreezeSkipsUnsupportedSource(t *testing.T) {
	file := &models.MediaFile{ID: 1, CodecVideo: "av1", VideoTracks: []models.VideoTrack{{Codec: "av1", Profile: "Main", BitDepth: 10, Width: 1920, Height: 1080}}}
	caps := tonemap.Capabilities{
		{Mode: tonemap.ModeHardware, Backend: "rkmpp", Filter: tonemap.HardwareFilterSiloOpenCL, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}},
		{Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterSilo, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}},
	}
	registry := &TransformationRegistryV3{entries: map[string]TransformationSpecV3{TransformationHDRToSDRToneMapV3: {Name: TransformationHDRToSDRToneMapV3, Available: true}}}
	input := PlannerInputV3{EffectiveFile: file, ToneMapCapabilities: caps, Settings: PlannerSettingsV3{HardwareToneMapEnabled: true, SoftwareToneMapEnabled: true}}
	recipe := resolveToneMapRecipeV3(input, SourceDescriptorV3{DynamicRange: tonemap.DynamicRangeHDR10}, registry)
	if recipe.mode != tonemap.ModeSoftware {
		t.Fatalf("froze %s, want CPU for AV1 on MPP", recipe.mode)
	}
}

func TestRKMPPRotationUsesCPUDecode(t *testing.T) {
	for _, typ := range []string{"Display Matrix", "3x3 displaymatrix"} {
		t.Run(typ, func(t *testing.T) {
			dir := t.TempDir()
			ffmpeg := filepath.Join(dir, "ffmpeg")
			if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
				t.Fatal(err)
			}
			sample := `{"streams":[{"side_data_list":[{"side_data_type":"` + typ + `","rotation":90}]}],"frames":[{}]}`
			if typ == "3x3 displaymatrix" {
				sample = `{"streams":[{}],"frames":[{"side_data_list":[{"side_data_type":"3x3 displaymatrix","rotation":90}]}]}`
			}
			probe := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '%s'\n", sample)
			if err := os.WriteFile(ffprobePathFromFFmpeg(ffmpeg), []byte(probe), 0755); err != nil {
				t.Fatal(err)
			}
			opts := TranscodeOpts{FFmpegPath: ffmpeg, InputPath: filepath.Join(dir, "phone.mp4"), HWAccel: "rkmpp", SourceVideoCodec: "h264", SourceVideoProfile: "High", SourceVideoBitDepth: 8, SourceVideoProgressive: true, SourceVideoWidth: 1920, SourceVideoHeight: 1080, TargetCodecVideo: "h264", TargetResolution: "720p", OutputDir: filepath.Join(dir, "out")}
			session, err := StartTranscode(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if !session.Opts().SoftwareVideoDecode {
				t.Fatal("rotated phone video still disables autorotation on DRM frames")
			}
		})
	}
}

// With hw_accel=auto and no hw_device, the tone-map probe has to smoke-test the
// GPU detection verified and execution will open: not a fixed renderD128 the
// host may not have (#5918), and not the first render node of the right vendor,
// which here fails its probe.
func TestResolveToneMapExecutorProbesTheVerifiedRenderDevice(t *testing.T) {
	env := setupHWAccelTest(t)
	env.addRenderDevice(t, "renderD128", "0x8086")
	env.addRenderDevice(t, "renderD129", "0x8086")
	device := filepath.Join(env.driDir, "renderD129")
	t.Cleanup(tonemap.InvalidateProbeCache)

	dir := t.TempDir()
	ffmpeg, logPath := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "commands.log")
	script := "#!/bin/sh\n" +
		fmt.Sprintf("printf '%%s\\n' \"$*\" >> %q\n", logPath) +
		"case \"$*\" in\n" +
		"  *renderD128*) exit 1 ;;\n" +
		"  *-hwaccels*) echo qsv ;;\n" +
		"  *-encoders*) printf ' V..... h264_qsv\\n V..... hevc_qsv\\n V..... libx264\\n' ;;\n" +
		"  *-filters*) printf ' ... tonemap_opencl V->V\\n ... hwmap V->V\\n ... scale_vaapi V->V\\n ... overlay_opencl VV->V\\n ... scale_opencl V->V\\n ... tonemapx V->V\\n ... zscale V->V\\n ... sidedata V->V\\n' ;;\n" +
		"esac\n"
	if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	opts, err := ResolveToneMapExecutor(context.Background(), TranscodeOpts{
		FFmpegPath:            ffmpeg,
		HWAccel:               HWAccelAuto,
		ToneMapPolicy:         tonemap.PolicyHardwareOnly,
		ToneMapMode:           tonemap.ModeHardware,
		ToneMapSourceKind:     tonemap.SourcePQ,
		ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: tonemap.SourceRevision{MediaFileID: 1, FileSize: 5},
	})
	if err != nil {
		t.Fatalf("ResolveToneMapExecutor() error = %v, want the QSV executor detection verified", err)
	}
	if opts.HWAccel != transcodeHWQSV || opts.ToneMapFilter != tonemap.HardwareFilterOpenCL {
		t.Fatalf("executor = %s/%s, want qsv/%s", opts.HWAccel, opts.ToneMapFilter, tonemap.HardwareFilterOpenCL)
	}
	logged := fakeFFmpegLog(t, fakeFFmpegBinary{path: ffmpeg, logPath: logPath})
	smokes := 0
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, tonemap.HardwareFilterOpenCL) {
			continue
		}
		smokes++
		if !strings.Contains(line, device) {
			t.Fatalf("hardware tone-map smoke ran on another device, want %s: %s", device, line)
		}
	}
	if smokes == 0 {
		t.Fatalf("no hardware tone-map smoke ran; commands:\n%s", logged)
	}
}
