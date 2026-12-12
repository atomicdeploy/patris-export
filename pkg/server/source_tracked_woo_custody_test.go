package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/pricingtransport"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

type fixtureTrackedWooClient struct {
	pricingCommandConnection
	prepare func() error
	stage   func([]byte) (pricingtransport.TrackedWooCustody, error)
	status  func(pricingtransport.TrackedWooIdentity) (pricingtransport.TrackedWooCustody, error)
}

func (c fixtureTrackedWooClient) PrepareReceive(context.Context) error { return c.prepare() }
func (c fixtureTrackedWooClient) StageTrackedWoo(_ context.Context, raw []byte) (pricingtransport.TrackedWooCustody, error) {
	return c.stage(raw)
}
func (c fixtureTrackedWooClient) TrackedWooStatus(_ context.Context, id pricingtransport.TrackedWooIdentity) (pricingtransport.TrackedWooCustody, error) {
	return c.status(id)
}
func (fixtureTrackedWooClient) Close() error { return nil }

func exerciseTrackedWooCustody(t *testing.T, s *Server, cfg appconfig.Config, before, sameUpdateNewCatalog sourceProductCreationsState,
	applied sourceDeliveryReceiptProbe, code string, seal trackedWooCrosswalkSeal) {
	t.Helper()
	raw, err := json.Marshal(seal)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := pricingtransport.TrackedWooIdentityForSeal(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Published POSIX typed custody pinned the same source payload with a
	// terminal fixture LF. New outbox offers are compact and seal their own
	// distinct body hash while retaining the same update/catalog identity.
	pinned, err := pricingtransport.TrackedWooIdentityForSeal(append(append([]byte(nil), raw...), '\n'))
	if err != nil || pinned.CandidateID != "83d03fe7f8acf7627c6bae6910b46f74bc0b799616a4dfadfbd2fe5a103a31e8" ||
		pinned.CrosswalkSHA != "606e61ec5d0ea9744aaad213cee2c6bd34163a5575041b1c288226abf444d040" ||
		identity.CandidateID != pinned.CandidateID || identity.CrosswalkSHA != "ec3e57a5b1bd21b2e6c6e614d40d3a812bb5b52fafb8e7575d1aec2e3b09c211" {
		t.Fatal("exact producer/WP custody bytes or deterministic candidate ID changed")
	}

	for _, mode := range []string{"queued", "recorded", "not_found", "default_off", "stale_before_first_write"} {
		t.Run(mode, func(t *testing.T) {
			settings := cfg
			stream := *cfg.SendUpdates.LifecycleStream
			settings.SendUpdates.LifecycleStream = &stream
			stream.StageTrackedWoo = mode != "default_off"
			if err := s.config.Replace(settings); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "outbox.json")
			now, _ := time.Parse(time.RFC3339Nano, applied.ObservedAt)
			open := func() *sourceDeliveryOutbox {
				t.Helper()
				outbox, err := newSourceDeliveryOutbox(s, path)
				if err != nil {
					t.Fatal(err)
				}
				outbox.now = func() time.Time { return now }
				if outbox.state.Active != nil || outbox.state.Latest != nil {
					t.Fatal("custody changed the ordinary catalog queue")
				}
				return outbox
			}
			outbox := open()
			if err := outbox.productCreations.persist(before); err != nil {
				t.Fatal(err)
			}
			receipt := func(state string, id pricingtransport.TrackedWooIdentity) pricingtransport.TrackedWooCustody {
				return pricingtransport.TrackedWooCustody{Schema: pricingtransport.TrackedWooCustodySchema, State: state, TrackedWooIdentity: id}
			}
			prepares, writes, reads := 0, 0, 0
			client := fixtureTrackedWooClient{
				prepare: func() error {
					prepares++
					if prepares == 1 {
						return errors.New("fixture preflight refused before any command")
					}
					if mode == "stale_before_first_write" {
						outbox.mu.Lock()
						state := outbox.productCreations.state
						state.NativeHead = nil
						err := outbox.productCreations.persist(state)
						outbox.mu.Unlock()
						if err != nil {
							t.Fatal(err)
						}
					}
					return nil
				},
				stage: func(body []byte) (pricingtransport.TrackedWooCustody, error) {
					writes++
					offer := open().productCreations.state.TrackedWooOffer
					if string(body) != string(raw) || offer == nil || offer.Phase != trackedWooUnknown || offer.TrackedWooIdentity != identity ||
						offer.SealedJSON != string(body) || !outbox.protectedInFlight {
						t.Error("irreversible command preceded durable exact reservation")
					}
					if mode == "queued" {
						return receipt(mode, identity), nil
					}
					return pricingtransport.TrackedWooCustody{}, &pricingtransport.Error{Code: "response_failed", OutcomeUnknown: true}
				},
				status: func(id pricingtransport.TrackedWooIdentity) (pricingtransport.TrackedWooCustody, error) {
					reads++
					if id != identity {
						t.Error("status did not use the already reserved identity")
					}
					if mode == "recorded" && reads == 1 {
						id.CrosswalkSHA = strings.Repeat("0", 64)
					}
					return receipt(mode, id), nil
				},
			}
			s.pricingCommands.factory = func(c pricingtransport.Config) (pricingCommandConnection, error) {
				if c.URL != "wss://owner.invalid/commands" || c.SourceID != before.SourceID || c.SourceDataset != before.Dataset ||
					c.Secret != trackedFixtureWooSecret || c.OwnerToken == "" || c.OwnerToken == c.Secret {
					t.Error("did not use the existing protected command scope")
				}
				return client, nil
			}
			defer func() { s.pricingCommands.factory = nil }()
			tick := func() bool {
				t.Helper()
				worked, _ := outbox.processTrackedWooOnce(t.Context())
				return worked
			}
			if mode == "default_off" {
				if tick() || prepares != 0 || open().productCreations.state.TrackedWooOffer != nil {
					t.Fatal("evidence-only enrollment attempted a handoff")
				}
				return
			}
			if !tick() || writes != 0 || reads != 0 {
				t.Fatal("failed connection preflight attempted a command")
			}
			outbox = open()
			offer := outbox.productCreations.state.TrackedWooOffer
			if offer == nil || offer.Phase != trackedWooPrepared || offer.TrackedWooIdentity != identity {
				t.Fatal("unattempted seal lost its exact preimage across re-open")
			}
			tick()
			outbox = open()
			if mode == "stale_before_first_write" {
				tick() // drop only the known unattempted stale offer
				if writes != 0 || reads != 0 || open().productCreations.state.TrackedWooOffer != nil {
					t.Fatal("stale, known unattempted proof was dispatched")
				}
				return
			}
			if mode != "queued" {
				if writes != 1 || reads != 0 || outbox.productCreations.state.TrackedWooOffer.Phase != trackedWooUnknown {
					t.Fatal("write outcome was not retained unknown across re-open")
				}
				tick() // not yet due
				if reads != 0 || writes != 1 {
					t.Fatal("pre-due restart dispatched a command")
				}
				now = now.Add(time.Hour)
				tick()
				outbox = open()
				if mode == "recorded" {
					if outbox.productCreations.state.TrackedWooOffer == nil {
						t.Fatal("foreign digest was accepted as an exact status")
					}
					now = now.Add(time.Hour)
					tick() // only another read, exact recorded receipt this time
					outbox = open()
				}
			}
			result := outbox.productCreations.state.Seen[code].TrackedWooResult
			if outbox.productCreations.state.TrackedWooOffer != nil || result == nil || result.State != mode ||
				result.TrackedWooIdentity != identity || writes != 1 {
				t.Fatal("restart did not retain the exact terminal custody receipt")
			}
			now = now.Add(time.Hour)
			beforeReads := reads
			if tick() || writes != 1 || reads != beforeReads {
				t.Fatal("terminal receipt permitted a second write or status")
			}
			if mode == "not_found" {
				record := *sameUpdateNewCatalog.Seen[code]
				record.TrackedWooResult = result
				next := sameUpdateNewCatalog
				next.Seen = maps.Clone(next.Seen)
				next.Seen[code] = &record
				if err := outbox.productCreations.persist(next); err != nil {
					t.Fatal(err)
				}
				outbox = open()
				if tick() || writes != 1 || reads != beforeReads {
					t.Fatal("new native catalog event incorrectly reopened an already attempted update")
				}
			}
		})
	}
}

func TestTrackedWooCustodyRequiresExplicitMatchedWSS(t *testing.T) {
	_, _, cfg, _, _ := protectedRuntimeFixture(t, "https://owner.invalid")
	for _, mode := range []string{"no_stream", "no_evidence", "http_only", "foreign_command_host"} {
		t.Run(mode, func(t *testing.T) {
			settings := cfg
			settings.SendUpdates.LifecycleStream = &updateout.LifecycleStreamConfig{
				Enabled: mode != "no_stream", ConsumerID: streamTestConsumer, TokenEnv: streamTestTokenEnv,
				NotifyTelegram: true, TrackUpdates: true, TrackWooEvidence: mode != "no_evidence", StageTrackedWoo: true,
			}
			switch mode {
			case "http_only":
				settings.Canonical.Pricing.Digitalogic.CommandWebSocketURL = ""
			case "foreign_command_host":
				settings.Canonical.Pricing.Digitalogic.CommandWebSocketURL = "wss://foreign.invalid/commands"
			default:
				settings.Canonical.Pricing.Digitalogic.CommandWebSocketURL = "wss://owner.invalid/commands"
			}
			if _, err := protectedCreationStreamConfig(settings); !errors.Is(err, errSourceProductLifecycleScope) {
				t.Fatal("invalid custody opt-in did not fail closed")
			}
		})
	}
}
