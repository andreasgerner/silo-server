package metadata

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/models"
)

// detailsClient answers GetMetadata from the IDs it is sent, after waiting at
// gate and then for delay, and records those IDs.
type detailsClient struct {
	fakePluginMetadataClient
	gate   *fetchGate
	delay  time.Duration
	answer func(ids map[string]string) (*pluginv1.MetadataItem, error)

	mu   sync.Mutex
	sent []map[string]string
}

func (c *detailsClient) GetMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err() // as a gRPC client answers
	}
	ids := map[string]string{}
	for key, value := range req.GetProviderIds().AsMap() {
		ids[key] = fmt.Sprint(value)
	}
	c.mu.Lock()
	c.sent = append(c.sent, ids)
	c.mu.Unlock()
	c.gate.wait()
	time.Sleep(c.delay) //nolint:forbidigo // fake time in a synctest bubble orders the calls' finish
	item, err := c.answer(ids)
	return &pluginv1.GetMetadataResponse{Item: item}, err
}

// MDBList is asked while the providers ahead of it are, but with the request and
// the effect it had when it was asked last: once per title, never without an
// advisory age it would have brought, and not at all when the run ends first.
func TestEnrichmentDetailsStartEarly(t *testing.T) {
	object := func(fields map[string]any) *structpb.Struct {
		value, err := structpb.NewStruct(fields)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	details := func(map[string]string) (*pluginv1.MetadataItem, error) {
		return &pluginv1.MetadataItem{Title: "Heat", Year: 1995, ContentRating: "R", ProviderIds: object(map[string]any{"tmdb": "100", "imdb": "tt0113277"})}, nil
	}
	// Like the real plugin, it asks by TMDB ID when it has one. Only that route
	// has the age.
	mdblist := func(sent map[string]string) (*pluginv1.MetadataItem, error) {
		item := &pluginv1.MetadataItem{ContentRating: "16"}
		if sent["tmdb"] == "100" {
			item.Metadata = object(map[string]any{"advisory_source": AdvisorySourceCommonSense, "advisory_age": 16})
		}
		return item, nil
	}
	fails := func(code codes.Code, message string) func(map[string]string) (*pluginv1.MetadataItem, error) {
		return func(map[string]string) (*pluginv1.MetadataItem, error) { return nil, status.Error(code, message) }
	}
	type ids = map[string]string

	for _, tc := range []struct {
		name      string
		stored    ids
		first     string // the provider ahead of MDBList
		answer    func(map[string]string) (*pluginv1.MetadataItem, error)
		delays    [2]time.Duration // of that provider and of MDBList
		nfo, both bool             // an unreadable NFO comes first; both calls must be in flight at once
		single    bool             // the plugin does not combine lookups
		paused    bool             // MDBList's quota pause ends after the first lookup
		reset     bool
		wantErr   string
		wantSent  []ids // to MDBList
		wantAge   int
	}{
		{
			name: "TMDB answers last", stored: ids{"tmdb": "100"}, first: "tmdb", answer: details, delays: [2]time.Duration{time.Second, 0},
			both: true, wantSent: []ids{{"tmdb": "100"}}, wantAge: 16,
		},
		{
			name: "MDBList answers last", stored: ids{"tmdb": "100"}, first: "tmdb", answer: details, delays: [2]time.Duration{0, time.Second},
			both: true, wantSent: []ids{{"tmdb": "100"}}, wantAge: 16,
		},
		{
			name: "the TMDB ID is found on the way", stored: ids{"tvdb": "200", "imdb": "tt0113277"}, first: "tvdb", answer: details,
			wantSent: []ids{{"tvdb": "200", "imdb": "tt0113277", "tmdb": "100"}}, wantAge: 16,
		},
		{
			// MDBList 0.2.0, which asks by IMDb ID when it has one.
			name: "a plugin that does not combine lookups", stored: ids{"tmdb": "100"}, first: "tmdb", answer: details, single: true,
			wantSent: []ids{{"tmdb": "100", "imdb": "tt0113277"}}, wantAge: 16,
		},
		{
			name: "MDBList's quota pause ends", stored: ids{"tmdb": "100"}, first: "tmdb", answer: details, delays: [2]time.Duration{time.Second, 0},
			paused: true, wantSent: []ids{{"tmdb": "100"}, {"tmdb": "100", "imdb": "tt0113277"}}, wantAge: 16,
		},
		{
			name: "TMDB rejects its ID", stored: ids{"tmdb": "100", "imdb": "tt0113277"}, first: "tmdb", answer: fails(codes.NotFound, "tmdb: HTTP 404"), delays: [2]time.Duration{time.Second, 0},
			wantSent: []ids{{"tmdb": "100", "imdb": "tt0113277"}, {"imdb": "tt0113277"}},
		},
		{
			name: "time runs out at TMDB", stored: ids{"tmdb": "100"}, first: "tmdb", answer: fails(codes.DeadlineExceeded, "tmdb timeout"),
			delays: [2]time.Duration{time.Minute, 0}, wantSent: []ids{{"tmdb": "100"}},
		},
		{
			name: "the NFO cannot be read", stored: ids{"tmdb": "100"}, first: "tmdb", answer: details, nfo: true,
			wantErr: errUnreadableNFO.Error(),
		},
		{
			name: "a reset stops at TMDB", stored: ids{"tmdb": "100"}, first: "tmdb", answer: fails(codes.Unavailable, "tmdb down"), reset: true,
			wantErr: "tmdb down",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bubbleAfterIDEpoch()
				first := &detailsClient{answer: tc.answer, delay: tc.delays[0]}
				last := &detailsClient{answer: mdblist, delay: tc.delays[1]}
				if tc.paused {
					last.answer = func(sent map[string]string) (*pluginv1.MetadataItem, error) {
						last.answer = mdblist
						return nil, status.Error(codes.ResourceExhausted, "mdblist: request quota spent")
					}
				}
				if tc.both {
					first.gate = newFetchGate(2)
					last.gate = first.gate
				}
				enrichment, err := NewPluginProviderFromCapability(2, "mdblist", "", []string{"imdb", "tmdb"}, false, nil, staticPluginClient{last})
				if err != nil {
					t.Fatal(err)
				}
				if !tc.single {
					enrichment.bulkLookupLimit = 100
				}
				chain := []Provider{newTestPluginProvider(t, tc.first, first), enrichment}
				if tc.nfo {
					chain = append([]Provider{unreadableNFOStub{&localHintStubProvider{}}}, chain...)
				}
				h := newTestHarness()
				h.itemRepo.items["movie"] = &models.MediaItem{
					ContentID: "movie", Type: "movie", Title: "Heat", Year: 1995, Status: "matched", DefaultMetadataLanguage: "en",
					TmdbID: tc.stored["tmdb"], TvdbID: tc.stored["tvdb"], ImdbID: tc.stored["imdb"],
				}

				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_, err = h.service.ProcessWithProviders(ctx, ProcessRequest{
					ContentID: "movie", Language: "en", Mode: ModeManualRefresh, resetToProvider: tc.reset,
				}, chain)
				if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				if tc.both {
					first.gate.check(t, "GetMetadata")
				}
				if !slices.EqualFunc(last.sent, tc.wantSent, maps.Equal) {
					t.Errorf("MDBList was sent %v, want %v", last.sent, tc.wantSent)
				}
				age := 0
				if stored := h.itemRepo.items["movie"].AdvisoryAge; stored != nil {
					age = *stored
				}
				if age != tc.wantAge {
					t.Errorf("stored advisory age = %d, want %d", age, tc.wantAge)
				}
				if rating := h.itemRepo.items["movie"].ContentRating; tc.wantAge > 0 && rating != "R" {
					t.Errorf("stored content rating = %q, want the first provider's R", rating)
				}
			})
		})
	}
}

// searchedClient also answers searches: with the title, or with searchErr. It
// waits at searchGate first.
type searchedClient struct {
	detailsClient
	searchGate *fetchGate
	searchOnce sync.Once
	searchErr  error
}

func (c *searchedClient) Search(context.Context, *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	c.searchOnce.Do(c.searchGate.wait) // A failed search is tried in other ways.
	if c.searchErr != nil {
		return nil, c.searchErr
	}
	return &pluginv1.SearchMetadataResponse{Results: []*pluginv1.ProviderSearchResult{{ProviderId: "100", Title: "Heat", Year: 1995}}}, nil
}

// A match whose file names the TMDB ID asks MDBList together with its search, and
// only once. When TMDB is down MDBList is still asked, as it was at its turn. An
// ID that TMDB rejects has cost one lookup and brings nothing.
func TestTaggedMatchAsksMDBListWithItsSearch(t *testing.T) {
	advisory, err := structpb.NewStruct(map[string]any{"advisory_source": AdvisorySourceCommonSense, "advisory_age": 16})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		tmdbErr error
		wantAge int
	}{
		{name: "a match", wantAge: 16},
		{name: "TMDB is down", tmdbErr: status.Error(codes.Unavailable, "tmdb down")},
		{name: "TMDB rejects the ID", tmdbErr: status.Error(codes.NotFound, "tmdb: HTTP 404")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bubbleAfterIDEpoch()
				gate := newFetchGate(2)
				tmdb := &searchedClient{searchGate: gate, searchErr: tc.tmdbErr, detailsClient: detailsClient{answer: func(map[string]string) (*pluginv1.MetadataItem, error) {
					return &pluginv1.MetadataItem{ProviderId: "100", Title: "Heat", Year: 1995}, tc.tmdbErr
				}}}
				mdblist := &detailsClient{gate: gate, answer: func(map[string]string) (*pluginv1.MetadataItem, error) {
					return &pluginv1.MetadataItem{Metadata: advisory}, nil
				}}
				enrichment, err := NewPluginProviderFromCapability(2, "mdblist", "", []string{"imdb", "tmdb"}, false, nil, staticPluginClient{mdblist})
				if err != nil {
					t.Fatal(err)
				}
				enrichment.bulkLookupLimit = 100
				h := newTestHarness()
				if _, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
					Hints: &MatchHints{Title: "Heat", Year: 1995, Type: "movie", TmdbID: "100"}, Language: "en", Mode: ModeInitialMatch,
				}, []Provider{newTestPluginProvider(t, "tmdb", tmdb), enrichment}); err != nil {
					t.Fatalf("match: %v", err)
				}
				if gate.timedOut || len(mdblist.sent) != 1 || mdblist.sent[0]["tmdb"] != "100" {
					t.Errorf("MDBList was sent %v (waited in vain for the search: %v), want one lookup by TMDB ID during it", mdblist.sent, gate.timedOut)
				}
				age := 0
				for _, item := range h.itemRepo.items {
					if item.AdvisoryAge != nil {
						age = *item.AdvisoryAge
					}
				}
				if age != tc.wantAge {
					t.Errorf("stored advisory age = %d, want %d", age, tc.wantAge)
				}
			})
		})
	}
}
