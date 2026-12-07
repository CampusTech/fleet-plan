package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Fleet 5 drops the Fleet 4 names fleet-plan reads. Fleet 4.96 already sends
// the new names next to the old ones, so decoding the new names works on both;
// where 4.96 lacks the new shape (software title lists), both are decoded.

func TestSoftwareTitleDecodesBothShapes(t *testing.T) {
	fmaID := uint(12)
	tests := []struct {
		name     string
		body     string
		wantPkg  *SoftwareTitlePackageMeta
		wantVPP  *SoftwareTitleAppStore
		wantNone bool
	}{
		{
			name: "fleet 5 arrays",
			body: `{"id":1,"name":"Chrome","packages":[{"name":"chrome.pkg","package_url":"https://x/c.pkg","self_service":true,"platform":"darwin","fleet_maintained_app_id":12}],"app_store_apps":null}`,
			wantPkg: &SoftwareTitlePackageMeta{
				Name: "chrome.pkg", PackageURL: "https://x/c.pkg", SelfService: true, Platform: "darwin", FleetMaintainedAppID: &fmaID,
			},
		},
		{
			name:    "fleet 5 app store",
			body:    `{"id":2,"name":"Xcode","packages":null,"app_store_apps":[{"app_store_id":"497799835","self_service":true,"platform":"darwin"}]}`,
			wantVPP: &SoftwareTitleAppStore{AppStoreID: "497799835", SelfService: true, Platform: "darwin"},
		},
		{
			// 4.96 list items lack fleet_maintained_app_id in packages[], so
			// the singular object wins when present.
			name: "fleet 4.96 singular plus packages",
			body: `{"id":1,"name":"Chrome","software_package":{"name":"chrome.pkg","platform":"darwin","fleet_maintained_app_id":12},"packages":[{"name":"chrome.pkg","platform":"darwin"}],"app_store_app":null}`,
			wantPkg: &SoftwareTitlePackageMeta{
				Name: "chrome.pkg", Platform: "darwin", FleetMaintainedAppID: &fmaID,
			},
		},
		{
			name:    "fleet 4.96 app store singular only",
			body:    `{"id":2,"name":"Xcode","software_package":null,"packages":null,"app_store_app":{"app_store_id":"497799835","platform":"darwin"}}`,
			wantVPP: &SoftwareTitleAppStore{AppStoreID: "497799835", Platform: "darwin"},
		},
		{name: "detected only", body: `{"id":3,"name":"zsh","packages":null,"app_store_apps":null}`, wantNone: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got SoftwareTitle
			if err := json.Unmarshal([]byte(tt.body), &got); err != nil {
				t.Fatal(err)
			}
			if tt.wantNone && (got.SoftwarePackage != nil || got.AppStoreApp != nil) {
				t.Fatalf("got package=%+v app=%+v, want neither", got.SoftwarePackage, got.AppStoreApp)
			}
			if tt.wantPkg != nil {
				if got.SoftwarePackage == nil {
					t.Fatal("SoftwarePackage: got nil")
				}
				g, w := *got.SoftwarePackage, *tt.wantPkg
				if g.Name != w.Name || g.PackageURL != w.PackageURL || g.SelfService != w.SelfService || g.Platform != w.Platform ||
					g.FleetMaintainedAppID == nil || *g.FleetMaintainedAppID != *w.FleetMaintainedAppID {
					t.Errorf("SoftwarePackage: got %+v, want %+v", g, w)
				}
			}
			if tt.wantVPP != nil && (got.AppStoreApp == nil || *got.AppStoreApp != *tt.wantVPP) {
				t.Errorf("AppStoreApp: got %+v, want %+v", got.AppStoreApp, tt.wantVPP)
			}
		})
	}
}

func TestFleet5ResourceShapes(t *testing.T) {
	// A fake Fleet 5: only new paths, params, and keys. A team_id query
	// parameter is a 422 there, as on the real server.
	mux := http.NewServeMux()
	reject := func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("team_id") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return true
		}
		return false
	}
	mux.HandleFunc("/api/v1/fleet/fleets", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprint(w, `{"fleets":[{"id":3,"name":"Workstations","software":{"packages":[],"app_store_apps":[]}}]}`)
		}
	})
	mux.HandleFunc("/api/v1/fleet/labels", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprint(w, `{"labels":[{"id":1,"name":"Global"},{"id":2,"name":"Fleet-scoped","fleet_id":3}]}`)
		}
	})
	mux.HandleFunc("/api/v1/fleet/software/fleet_maintained_apps", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprint(w, `{"fleet_maintained_apps":[]}`)
		}
	})
	mux.HandleFunc("/api/v1/fleet/policies", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprint(w, `{"policies":[{"id":1,"name":"P"}]}`)
		}
	})
	mux.HandleFunc("/api/v1/fleet/reports", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprintf(w, `{"reports":[{"id":1,"name":"Q for %s"}]}`, r.URL.Query().Get("fleet_id"))
		}
	})
	mux.HandleFunc("/api/v1/fleet/software/titles", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprint(w, `{"software_titles":[{"id":9,"name":"Xcode","packages":null,"app_store_apps":[{"app_store_id":"1"}]}],"meta":{"has_next_results":false}}`)
		}
	})
	mux.HandleFunc("/api/v1/fleet/configuration_profiles", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprint(w, `{"profiles":[{"profile_uuid":"u","name":"Wi-Fi"}],"meta":{"has_next_results":false}}`)
		}
	})
	mux.HandleFunc("/api/v1/fleet/scripts", func(w http.ResponseWriter, r *http.Request) {
		if !reject(w, r) {
			fmt.Fprint(w, `{"scripts":[{"id":4,"name":"a.sh","fleet_id":3}],"meta":{"has_next_results":false}}`)
		}
	})
	mux.HandleFunc("/api/v1/fleet/scripts/4", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "echo hi")
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	state, err := testClient(t, ts, "tok").FetchAll(context.Background())
	if err != nil {
		t.Fatalf("FetchAll: %v", err)
	}
	if len(state.Teams) != 1 || state.Teams[0].Name != "Workstations" {
		t.Fatalf("teams: got %+v", state.Teams)
	}
	team := state.Teams[0]
	if len(team.Policies) != 1 || len(team.Queries) != 1 || team.Queries[0].Name != "Q for 3" {
		t.Errorf("policies=%+v queries=%+v", team.Policies, team.Queries)
	}
	if len(team.SoftwareTitles) != 1 || team.SoftwareTitles[0].AppStoreApp == nil {
		t.Errorf("software titles: got %+v", team.SoftwareTitles)
	}
	if len(team.Profiles) != 1 || len(team.Scripts) != 1 || team.Scripts[0].TeamID != 3 {
		t.Errorf("profiles=%+v scripts=%+v", team.Profiles, team.Scripts)
	}
	if len(state.Labels) != 2 || state.Labels[0].TeamID != nil || state.Labels[1].TeamID == nil || *state.Labels[1].TeamID != 3 {
		t.Errorf("labels: got %+v", state.Labels)
	}
}

func TestSoftwareTitleUnmarshalRejectsMalformedJSON(t *testing.T) {
	for _, in := range []string{`{"id": "not-a-number"}`, `{"packages": {}}`, `[`} {
		var s SoftwareTitle
		if err := json.Unmarshal([]byte(in), &s); err == nil {
			t.Errorf("json.Unmarshal(%s) = nil error, want error", in)
		}
	}
}
