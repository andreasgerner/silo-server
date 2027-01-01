package downloads

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

type rockchipFreezeSettings struct{}

func (rockchipFreezeSettings) GetAll(context.Context) (map[string]string, error) {
	return map[string]string{config.PlaybackTranscodeHardwareToneMapSettingKey: "true", config.PlaybackTranscodeSoftwareToneMapSettingKey: "true"}, nil
}

type rockchipFreezePreparer struct {
	lifecycleTestPreparer
	backend string
}

func (p *rockchipFreezePreparer) LocalFallbackAllowed(context.Context) bool { return false }
func (p *rockchipFreezePreparer) ToneMapCapabilities(context.Context) (tonemap.ProbeResult, error) {
	return tonemap.ProbeResult{Capabilities: tonemap.Capabilities{{Mode: tonemap.ModeHardware, Backend: p.backend, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}}, {Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}}}}, nil
}
func (p *rockchipFreezePreparer) ToneMapModeAvailable(context.Context, tonemap.Mode, tonemap.SourceKind) (bool, error) {
	return true, nil
}
func TestRockchipDownloadFreezeUsesSourceEligibleMode(t *testing.T) {
	for _, backend := range []string{"rkmpp", "vaapi"} {
		t.Run(backend, func(t *testing.T) {
			file := &models.MediaFile{ID: 1, CodecVideo: "av1", VideoTracks: []models.VideoTrack{{Codec: "av1", Profile: "Main", BitDepth: 10, Width: 1920, Height: 1080, VideoRange: "HDR10", ColorTransfer: "smpte2084"}}}
			manager := &ArtifactManager{preparer: &rockchipFreezePreparer{backend: backend}, settings: rockchipFreezeSettings{}}
			target, err := manager.resolveToneMapTarget(t.Context(), file, playback.PrepareTarget{CodecVideo: "h264"})
			if err != nil {
				t.Fatal(err)
			}
			want := tonemap.ModeHardware
			if backend == "rkmpp" {
				want = tonemap.ModeSoftware
			}
			if target.ToneMapMode != want {
				t.Fatalf("froze %s, want %s", target.ToneMapMode, want)
			}
		})
	}
}

func TestParamsHashStableAndDistinct(t *testing.T) {
	params := paramsHashParams{
		format: "transcode", container: "mp4", codecVideo: "h264", codecAudio: "aac", resolution: "1080p",
		audioTrackIndex: -1, targetBitrateKbps: 10000, policy: tonemap.PolicyNone,
	}
	base := paramsHashWithToneMapRevision(params)
	if again := paramsHashWithToneMapRevision(params); again != base {
		t.Fatalf("params hash not stable: %q != %q", base, again)
	}
	for name, change := range map[string]func(*paramsHashParams){
		"format":           func(p *paramsHashParams) { p.format = "remux" },
		"video codec":      func(p *paramsHashParams) { p.codecVideo = "hevc" },
		"resolution":       func(p *paramsHashParams) { p.resolution = "720p" },
		"audio track":      func(p *paramsHashParams) { p.audioTrackIndex = 1 },
		"bitrate":          func(p *paramsHashParams) { p.targetBitrateKbps = 5000 },
		"subtitle burn-in": func(p *paramsHashParams) { p.subtitleBurnIn = true },
	} {
		other := params
		change(&other)
		if paramsHashWithToneMapRevision(other) == base {
			t.Fatalf("%s did not change the artifact hash", name)
		}
	}
}

type lifecycleTestPreparer struct {
	deleted       string
	prepared      PreparedArtifact
	resolveErr    error
	resolvedNode  int
	resolvedURL   string
	resolvedGroup string
	stat          downloadprepare.Result
	statError     error
	statIDs       []string
	statStarted   atomic.Int32
	statWait      bool
	deleteErr     error
	deleteStarted chan struct{}
	deleteWait    bool
}

func (p *lifecycleTestPreparer) PrepareFile(context.Context, string, playback.TranscodeOpts, string) (PreparedArtifact, error) {
	return p.prepared, nil
}
func (p *lifecycleTestPreparer) ResolveArtifact(_ context.Context, artifact *Artifact) error {
	if p.resolvedNode != 0 {
		artifact.OriginNodeID = p.resolvedNode
	}
	if p.resolvedURL != "" {
		artifact.OriginNodeURL = p.resolvedURL
		artifact.OriginNodeGroup = p.resolvedGroup
	}
	return p.resolveErr
}
func (p *lifecycleTestPreparer) StatArtifact(ctx context.Context, artifact *Artifact) (downloadprepare.Result, error) {
	if p.statWait {
		p.statStarted.Add(1)
		select {
		case <-ctx.Done():
			return downloadprepare.Result{}, ctx.Err()
		case <-time.After(2 * time.Second):
			return downloadprepare.Result{}, context.DeadlineExceeded
		}
	}
	p.statIDs = append(p.statIDs, artifact.ID)
	return p.stat, p.statError
}
func (p *lifecycleTestPreparer) DeleteArtifact(ctx context.Context, artifact *Artifact) error {
	p.deleted = artifact.OriginArtifactID
	if p.deleteStarted != nil {
		close(p.deleteStarted)
	}
	if p.deleteWait {
		<-ctx.Done()
		return ctx.Err()
	}
	return p.deleteErr
}

type fakeUserRepo struct{ user *models.User }

func (f fakeUserRepo) GetByID(context.Context, int) (*models.User, error) { return f.user, nil }

func ptrBool(value bool) *bool { return &value }

// poolHarness feeds drainPool a fixed queue and holds every job until the
// test releases it, so the test can count how many run at once.
type poolHarness struct {
	limit   atomic.Int64
	mu      sync.Mutex
	queue   []*Artifact
	running map[string]chan struct{}
	started int
	// claimErr, when set, fails the next claim once.
	claimErr error
	// expired, when set, makes every running job claimable again, as a
	// running row is once its lease lapses.
	expired bool
}

func newPoolHarness(jobs, limit int) *poolHarness {
	h := &poolHarness{running: map[string]chan struct{}{}}
	h.limit.Store(int64(limit))
	for i := range jobs {
		h.queue = append(h.queue, &Artifact{ID: fmt.Sprintf("job-%d", i)})
	}
	return h
}

func (h *poolHarness) claim(_ context.Context, running []string) (*Artifact, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.claimErr; err != nil {
		h.claimErr = nil
		return nil, err
	}
	if h.expired {
		for id := range h.running {
			if !slices.Contains(running, id) {
				return &Artifact{ID: id}, nil
			}
		}
	}
	if len(h.queue) == 0 {
		return nil, ErrNoArtifactJob
	}
	a := h.queue[0]
	h.queue = h.queue[1:]
	return a, nil
}

func (h *poolHarness) run(ctx context.Context, a *Artifact) {
	release := make(chan struct{})
	h.mu.Lock()
	h.running[a.ID] = release
	h.started++
	h.mu.Unlock()
	// The test context ends when a failed assertion returns early, so held
	// jobs exit and the failure is reported instead of a synctest deadlock.
	select {
	case <-release:
	case <-ctx.Done():
	}
	h.mu.Lock()
	delete(h.running, a.ID)
	h.mu.Unlock()
}

func (h *poolHarness) counts() (running, started int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.running), h.started
}

func (h *poolHarness) finishOne() {
	h.mu.Lock()
	for _, release := range h.running {
		close(release)
		break
	}
	h.mu.Unlock()
}

// settle lets the pool's recheck timer fire and every goroutine block again.
func settle() {
	time.Sleep(3 * prepareLimitRecheck) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
	synctest.Wait()
}

func (h *poolHarness) start(t *testing.T) chan error {
	done := make(chan error, 1)
	go func() {
		done <- drainPool(t.Context(), func() int { return int(h.limit.Load()) }, prepareLimitRecheck, h.claim, h.run)
	}()
	synctest.Wait()
	return done
}

// A running job whose lease lapsed, as when its heartbeat failed through a
// database outage, is claimable again. The pool must not claim and start it a
// second time, which would encode the same output path twice.
func TestDrainPoolDoesNotReclaimItsRunningJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(1, 2)
		done := h.start(t)
		h.mu.Lock()
		h.expired = true
		h.mu.Unlock()
		settle()
		if running, started := h.counts(); running != 1 || started != 1 {
			t.Fatalf("after its lease lapsed: running = %d, started = %d; want 1, 1", running, started)
		}

		h.finishOne()
		settle()
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}
