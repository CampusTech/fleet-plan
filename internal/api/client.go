// Package api provides a read-only Fleet REST API client. It only performs GET
// requests and enforces this at the type level -- there are no exported methods
// that perform writes. This is intentional and permanent.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// Client is a read-only Fleet REST API client.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client

	maxAttempts  int           // GET attempts before giving up; <= 0 means 3
	retryBackoff time.Duration // linear backoff unit between attempts
}

// NewClient creates a new read-only Fleet API client.
// Returns an error if the URL uses plain HTTP (token would be sent in cleartext).
func NewClient(baseURL, token string) (*Client, error) {
	baseURL = strings.TrimRight(baseURL, "/")

	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid Fleet server URL %q: must include scheme and host", baseURL)
	}

	insecure := os.Getenv("FLEET_PLAN_INSECURE") == "1"
	if strings.ToLower(parsed.Scheme) == "http" {
		if !insecure {
			return nil, fmt.Errorf("refusing to send API token over plain HTTP (%s)\nUse https:// or set FLEET_PLAN_INSECURE=1 to override", baseURL)
		}
		fmt.Fprintf(os.Stderr, "warning: FLEET_PLAN_INSECURE=1, sending API token over plain HTTP\n")
	}

	return &Client{
		baseURL: baseURL,
		token:   token,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		maxAttempts:  3,
		retryBackoff: 2 * time.Second,
	}, nil
}

// get performs a GET request and decodes JSON into dest. Transient failures
// (client timeout, 429, 502, 503, 504) are retried with linear backoff:
// Cloud Run backends such as fleet-api-bulk scale to zero and can take longer
// than the client timeout to cold start.
func (c *Client) get(ctx context.Context, path string, query url.Values, dest any) error {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	attempts := c.maxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	var err error
	for attempt := 1; ; attempt++ {
		err = c.getOnce(ctx, u, path, dest)
		if err == nil || attempt >= attempts || !retryable(ctx, err) {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("request to %s: %w", path, ctx.Err())
		case <-time.After(c.retryBackoff * time.Duration(attempt)):
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("request to %s: %w (last error: %v)", path, ctxErr, err)
	}
	return err
}

// getFallback GETs newPath, and oldPath when the server has no route for
// newPath: Fleet 4 answers a Fleet 5 path with 404, and Fleet 5 answers a
// removed Fleet 4 path with 410. When both fail that way, the newPath error
// is returned, so callers still see a 404 for a missing resource.
func (c *Client) getFallback(ctx context.Context, newPath, oldPath string, query url.Values, dest any) error {
	err := c.get(ctx, newPath, query, dest)
	if !isMissingRoute(err) {
		return err
	}
	if oldErr := c.get(ctx, oldPath, query, dest); !isMissingRoute(oldErr) {
		return oldErr
	}
	return err
}

func isMissingRoute(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusGone)
}

func (c *Client) getOnce(ctx context.Context, u, path string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request to %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return &HTTPError{
			StatusCode: resp.StatusCode,
			URL:        u,
			Body:       string(body),
		}
	}

	if err := json.NewDecoder(resp.Body).Decode(dest); err != nil {
		return fmt.Errorf("decoding response from %s: %w", path, err)
	}

	return nil
}

// retryable reports whether a failed GET is worth retrying. The caller's ctx
// being done is never retryable; a timeout then can only be the http.Client's.
func retryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout() || errors.Is(err, context.DeadlineExceeded)
}

// HTTPError represents a non-200 HTTP response.
type HTTPError struct {
	StatusCode int
	URL        string
	Body       string
}

func (e *HTTPError) Error() string {
	body := strings.ReplaceAll(e.Body, "\n", " ")
	body = strings.ReplaceAll(body, "\r", " ")
	return fmt.Sprintf("HTTP %d from %s: %s", e.StatusCode, e.URL, body)
}

// refusedStatus returns the HTTP status of err.
func refusedStatus(err error) int {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode
	}
	return 0
}

// isPermissionError returns true if err is an HTTP 402, 403, or 404: Fleet
// refused the resource, and the plan skips it instead of failing. Only a 403
// is certainly the token (e.g. gitops role restrictions); a 404 can be a
// server without the endpoint, and a 402 a Premium-only endpoint on Fleet
// Free.
func isPermissionError(err error) bool {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.StatusCode {
	case http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

// maxProfileContentSize caps a downloaded configuration profile. It matches
// the parser's own limit for reading a local profile, so both sides of the
// comparison accept exactly the same range of files.
const maxProfileContentSize = 10 << 20

// ---------- Response types ----------

// FleetState holds the complete current state fetched from the Fleet API.
type FleetState struct {
	Teams                  []Team
	Labels                 []Label
	FleetMaintainedCatalog []FleetMaintainedApp
	Config                 map[string]any // from GET /api/v1/fleet/config
	GlobalPolicies         []Policy       // from GET /api/v1/fleet/policies (no fleet_id)
	GlobalQueries          []Query        // from GET /api/v1/fleet/reports (no fleet_id)
	NoTeam                 *NoTeam        // "hosts on no team" bucket, when requested
}

// NoTeam holds the current state of Fleet's "hosts on no team" bucket, which
// the /fleets endpoint does not return. Its resources live behind fleet_id=0.
//
// Queries are absent by design: Fleet scopes queries to a real team or to the
// global scope, so a no-team file cannot define them. Managed software is
// absent too — Fleet only reports configured packages through the fleets list,
// which excludes this bucket.
type NoTeam struct {
	Policies []Policy
	Profiles []Profile
	Scripts  []Script
	// HTTP status (403 or 404) that refused each resource; 0 when it was read.
	PoliciesUnavailable int
	ProfilesUnavailable int
	ScriptsUnavailable  int
}

// FetchOptions selects the optional scopes FetchAll retrieves. Both cost extra
// round trips, so callers ask for them only when the repo defines them.
type FetchOptions struct {
	// Global fetches /config, global policies, and global queries.
	Global bool
	// NoTeam fetches the "hosts on no team" bucket (fleet_id=0).
	NoTeam bool
}

// Team represents a Fleet team with its associated resources.
// Policies/queries/profiles are fetched via separate endpoints.
// Managed software definitions come directly from /fleets[].software.
type Team struct {
	ID                  uint         `json:"id"`
	Name                string       `json:"name"`
	Software            TeamSoftware `json:"software"`
	Policies            []Policy
	Queries             []Query
	Profiles            []Profile // populated by GetProfiles
	Scripts             []Script  `json:"-"` // populated by GetScripts
	SoftwareTitles      []SoftwareTitle
	SoftwareUnavailable int // HTTP status (403/404) that refused GetSoftware; 0 when read
	ProfilesUnavailable int // HTTP status (403/404) that refused GetProfiles; 0 when read
	ScriptsUnavailable  int // HTTP status (403/404) that refused GetScripts; 0 when read

	// Settings holds the raw team object as returned by the API, so the
	// settings blocks a team YAML configures (webhook_settings,
	// host_expiry_settings, integrations, features) can be diffed field by
	// field. Populated by UnmarshalJSON.
	Settings map[string]any `json:"-"`
}

// UnmarshalJSON decodes a team twice: once into the typed struct and once into
// a generic map kept in Settings. The map is what the settings diff compares
// against, and keeping it avoids having to model every settings sub-key Fleet
// may add.
func (t *Team) UnmarshalJSON(data []byte) error {
	type teamAlias Team // avoid recursing into this method
	var alias teamAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*t = Team(alias)
	// A team that does not decode as an object is a server-side surprise, not
	// something to fail the whole diff over: leave Settings nil.
	_ = json.Unmarshal(data, &t.Settings)
	return nil
}

// TeamSoftware mirrors /api/v1/fleet/fleets[].software for managed software
// definitions configured in Fleet/GitOps.
type TeamSoftware struct {
	Packages        []TeamSoftwarePackage `json:"packages"`
	FleetMaintained []TeamFleetApp        `json:"fleet_maintained_apps"`
	AppStoreApps    []TeamAppStoreApp     `json:"app_store_apps"`
}

// TeamSoftwarePackage is an installer package assigned to a team.
type TeamSoftwarePackage struct {
	URL                string   `json:"url"`
	HashSHA256         string   `json:"hash_sha256"`
	SelfService        bool     `json:"self_service"`
	Categories         []string `json:"categories"`
	ReferencedYAMLPath string   `json:"referenced_yaml_path"`
}

// TeamFleetApp is a Fleet-maintained app assigned to a team.
type TeamFleetApp struct {
	Slug              string   `json:"slug"`
	SelfService       bool     `json:"self_service"`
	Categories        []string `json:"categories"`
	TitleID           uint     `json:"-"` // software title ID, for fetching detail
	TeamID            uint     `json:"-"`
	InstallScript     string   `json:"-"` // populated from title detail endpoint
	UninstallScript   string   `json:"-"`
	PreInstallQuery   string   `json:"-"`
	PostInstallScript string   `json:"-"`
	// DetailUnavailable is set when the software title detail could not be
	// read (any error, or a title with no software package). Categories and
	// scripts are then unknown rather than empty, and must not be diffed as
	// though Fleet had none.
	DetailUnavailable bool `json:"-"`
	// DetailForbidden is set when that failure was a 403, i.e. the token
	// lacks access to the title detail endpoint.
	DetailForbidden bool `json:"-"`
	// DetailError is the reason the detail could not be read.
	DetailError string `json:"-"`
}

// TeamAppStoreApp is a VPP App Store app assigned to a team.
type TeamAppStoreApp struct {
	AppStoreID  string   `json:"app_store_id"`
	SelfService bool     `json:"self_service"`
	Categories  []string `json:"categories"`
}

// FleetMaintainedApp is an entry from Fleet's maintained-app catalog.
type FleetMaintainedApp struct {
	ID              uint   `json:"id"`
	SoftwareTitleID uint   `json:"software_title_id"`
	Slug            string `json:"slug"`
	Name            string `json:"name"`
	Platform        string `json:"platform"`
}

// Policy represents a Fleet policy as returned by the API.
type Policy struct {
	ID               uint     `json:"id"`
	Name             string   `json:"name"`
	Query            string   `json:"query"`
	Description      string   `json:"description"`
	Resolution       string   `json:"resolution"`
	Platform         string   `json:"platform"`
	Critical         bool     `json:"critical"`
	PassingHostCount uint     `json:"passing_host_count"`
	FailingHostCount uint     `json:"failing_host_count"`
	LabelsIncludeAny []string `json:"-"` // normalized from API response
	LabelsExcludeAny []string `json:"-"`
}

// labelIdent is how Fleet reports a label scoping entry on policies and
// profiles: {"id":7,"name":"pilots"}. fleet-gitops refers to labels by name.
type labelIdent struct {
	Name string `json:"name"`
}

func labelNames(idents []labelIdent) []string {
	if len(idents) == 0 {
		return nil
	}
	names := make([]string, len(idents))
	for i, l := range idents {
		names[i] = l.Name
	}
	return names
}

// UnmarshalJSON decodes Fleet's label scoping objects into label names.
func (p *Policy) UnmarshalJSON(b []byte) error {
	type plain Policy
	var raw struct {
		plain
		LabelsIncludeAny []labelIdent `json:"labels_include_any"`
		LabelsExcludeAny []labelIdent `json:"labels_exclude_any"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*p = Policy(raw.plain)
	p.LabelsIncludeAny = labelNames(raw.LabelsIncludeAny)
	p.LabelsExcludeAny = labelNames(raw.LabelsExcludeAny)
	return nil
}

// Query represents a Fleet query.
type Query struct {
	ID       uint   `json:"id"`
	Name     string `json:"name"`
	Query    string `json:"query"`
	Interval uint   `json:"interval"`
	Platform string `json:"platform"`
	Logging  string `json:"logging"`
}

// SoftwareTitle represents a software title in Fleet.
type SoftwareTitle struct {
	ID              uint                      `json:"id"`
	Name            string                    `json:"name"`
	Source          string                    `json:"source"`
	HostCount       uint                      `json:"hosts_count"`
	AppStoreApp     *SoftwareTitleAppStore    `json:"app_store_app"`
	SoftwarePackage *SoftwareTitlePackageMeta `json:"software_package"`
}

// UnmarshalJSON fills SoftwarePackage and AppStoreApp from the packages and
// app_store_apps arrays when the singular objects are absent. Fleet 5 lists
// send only the arrays; Fleet 4.96 lists send the singular objects (its
// packages entries lack fleet_maintained_app_id, and it has no app_store_apps).
func (s *SoftwareTitle) UnmarshalJSON(b []byte) error {
	type plain SoftwareTitle
	var raw struct {
		plain
		Packages     []SoftwareTitlePackageMeta `json:"packages"`
		AppStoreApps []SoftwareTitleAppStore    `json:"app_store_apps"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*s = SoftwareTitle(raw.plain)
	if s.SoftwarePackage == nil && len(raw.Packages) > 0 {
		s.SoftwarePackage = &raw.Packages[0]
	}
	if s.AppStoreApp == nil && len(raw.AppStoreApps) > 0 {
		s.AppStoreApp = &raw.AppStoreApps[0]
	}
	return nil
}

// SoftwareTitleAppStore contains app-store-specific metadata for a title.
type SoftwareTitleAppStore struct {
	AppStoreID  string `json:"app_store_id"`
	SelfService bool   `json:"self_service"`
	Platform    string `json:"platform"`
}

// SoftwareTitlePackageMeta contains package metadata for a title.
type SoftwareTitlePackageMeta struct {
	Name                 string `json:"name"`
	PackageURL           string `json:"package_url"`
	SelfService          bool   `json:"self_service"`
	Platform             string `json:"platform"`
	FleetMaintainedAppID *uint  `json:"fleet_maintained_app_id"`
}

// SoftwareTitleDetail is the full response from GET /api/v1/fleet/software/titles/:id.
// It includes script content not available in the list endpoint. Packages
// replaces Fleet 4's software_package (its first entry), which Fleet 5 drops.
type SoftwareTitleDetail struct {
	ID       uint                         `json:"id"`
	Name     string                       `json:"name"`
	Packages []SoftwareTitleDetailPackage `json:"packages"`
}

// SoftwareTitleDetailPackage contains the full package metadata including scripts.
type SoftwareTitleDetailPackage struct {
	InstallScript        string   `json:"install_script"`
	Categories           []string `json:"categories"`
	UninstallScript      string   `json:"uninstall_script"`
	PreInstallQuery      string   `json:"pre_install_query"`
	PostInstallScript    string   `json:"post_install_script"`
	SelfService          bool     `json:"self_service"`
	Platform             string   `json:"platform"`
	FleetMaintainedAppID *uint    `json:"fleet_maintained_app_id"`
}

// Label represents a Fleet label.
type Label struct {
	ID                  uint   `json:"id"`
	Name                string `json:"name"`
	Description         string `json:"description"`
	Query               string `json:"query"`
	Platform            string `json:"platform"`
	HostCount           uint   `json:"host_count"`
	LabelMembershipType string `json:"label_membership_type"` // "dynamic", "manual", "host_vitals"
	LabelType           string `json:"label_type"`            // "regular" or "builtin"
	TeamID              *uint  `json:"fleet_id"`              // nil for global labels
}

// Profile represents an MDM configuration profile.
type Profile struct {
	ProfileUUID string `json:"profile_uuid"`
	Name        string `json:"name"`
	Platform    string `json:"platform"`
	// Checksum is the base64 MD5 of the stored profile. Comparing it against
	// the local file's checksum decides whether the content has to be
	// downloaded at all.
	Checksum string `json:"checksum"`
	// Content is the raw profile, populated on demand by GetProfileContent.
	Content string `json:"-"`
	// Label scoping, normalized to names from Fleet's {"id","name"} objects.
	LabelsIncludeAll []string `json:"-"`
	LabelsIncludeAny []string `json:"-"`
	LabelsExcludeAny []string `json:"-"`
}

// UnmarshalJSON decodes Fleet's label scoping objects into label names.
func (p *Profile) UnmarshalJSON(b []byte) error {
	type plain Profile
	var raw struct {
		plain
		LabelsIncludeAll []labelIdent `json:"labels_include_all"`
		LabelsIncludeAny []labelIdent `json:"labels_include_any"`
		LabelsExcludeAny []labelIdent `json:"labels_exclude_any"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*p = Profile(raw.plain)
	p.LabelsIncludeAll = labelNames(raw.LabelsIncludeAll)
	p.LabelsIncludeAny = labelNames(raw.LabelsIncludeAny)
	p.LabelsExcludeAny = labelNames(raw.LabelsExcludeAny)
	return nil
}

// Script represents a Fleet script assigned to a team.
type Script struct {
	ID      uint   `json:"id"`
	Name    string `json:"name"`
	TeamID  uint   `json:"fleet_id"`
	Content string `json:"-"` // populated by GetScriptContent
}

// ---------- API response wrappers ----------

type teamsResponse struct {
	Teams []Team `json:"fleets"`
}

type policiesResponse struct {
	Policies []Policy `json:"policies"`
}

type queriesResponse struct {
	Queries []Query `json:"reports"`
}

type softwareResponse struct {
	SoftwareTitles []SoftwareTitle `json:"software_titles"`
	Meta           struct {
		HasNextResults bool `json:"has_next_results"`
	} `json:"meta"`
}

type labelsResponse struct {
	Labels []Label `json:"labels"`
}

type profilesResponse struct {
	Profiles []Profile `json:"profiles"`
	Meta     struct {
		HasNextResults bool `json:"has_next_results"`
	} `json:"meta"`
}

type scriptsResponse struct {
	Scripts []Script `json:"scripts"`
	Meta    struct {
		HasNextResults bool `json:"has_next_results"`
	} `json:"meta"`
}

type fleetMaintainedAppsResponse struct {
	FleetMaintainedApps []FleetMaintainedApp `json:"fleet_maintained_apps"`
	Meta                struct {
		HasNextResults bool `json:"has_next_results"`
	} `json:"meta"`
}

// ---------- Fetch methods ----------

// GetConfig fetches the Fleet server configuration (org_settings, agent_options, etc.).
func (c *Client) GetConfig(ctx context.Context) (map[string]any, error) {
	var result map[string]any
	if err := c.get(ctx, "/api/v1/fleet/config", nil, &result); err != nil {
		return nil, fmt.Errorf("fetching config: %w", err)
	}
	return result, nil
}

// AddMovedConfig adds settings Fleet serves from their own endpoints rather
// than /config, at the paths default.yml configures them under, so they can
// be diffed like the rest of org_settings:
//
//   - certificate_authorities.ndes_scep_proxy: url, admin_url, username (the
//     password is write-only). The other CA types are lists whose entries
//     carry secrets, so they are left out.
//   - mdm.end_user_license_agreement: the uploaded file's name, or "" when
//     none is uploaded (Fleet answers 404).
//
// A setting the token cannot read is left out, and the diff reports it as
// not diffed.
func (c *Client) AddMovedConfig(ctx context.Context, cfg map[string]any) error {
	var cas struct {
		CertificateAuthorities []struct {
			ID   uint   `json:"id"`
			Type string `json:"type"`
		} `json:"certificate_authorities"`
	}
	err := c.get(ctx, "/api/v1/fleet/certificate_authorities", nil, &cas)
	switch {
	case err == nil:
		// Read, so a missing NDES proxy diffs as one being added.
		cfg["certificate_authorities"] = map[string]any{}
	case !isPermissionError(err):
		return fmt.Errorf("fetching certificate authorities: %w", err)
	}
	for _, ca := range cas.CertificateAuthorities {
		if ca.Type != "ndes_scep_proxy" {
			continue
		}
		var ndes struct {
			URL      string `json:"url"`
			AdminURL string `json:"admin_url"`
			Username string `json:"username"`
		}
		err := c.get(ctx, fmt.Sprintf("/api/v1/fleet/certificate_authorities/%d", ca.ID), nil, &ndes)
		if err != nil {
			if isPermissionError(err) {
				delete(cfg, "certificate_authorities")
				break
			}
			return fmt.Errorf("fetching certificate authority %d: %w", ca.ID, err)
		}
		cfg["certificate_authorities"] = map[string]any{"ndes_scep_proxy": map[string]any{
			"url": ndes.URL, "admin_url": ndes.AdminURL, "username": ndes.Username,
		}}
	}

	var eula struct {
		Name string `json:"name"`
	}
	err = c.get(ctx, "/api/v1/fleet/setup_experience/eula/metadata", nil, &eula)
	var httpErr *HTTPError
	switch {
	case err == nil, errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound:
	case isPermissionError(err):
		return nil
	default:
		return fmt.Errorf("fetching EULA metadata: %w", err)
	}
	mdm, _ := cfg["mdm"].(map[string]any)
	if mdm == nil {
		mdm = map[string]any{}
		cfg["mdm"] = mdm
	}
	mdm["end_user_license_agreement"] = eula.Name
	return nil
}

// GetTeams fetches all teams (Fleet 5 "fleets") with pagination.
func (c *Client) GetTeams(ctx context.Context) ([]Team, error) {
	var all []Team
	page := 0
	for {
		q := url.Values{
			"per_page": {"250"},
			"page":     {strconv.Itoa(page)},
		}
		var resp teamsResponse
		if err := c.get(ctx, "/api/v1/fleet/fleets", q, &resp); err != nil {
			return nil, fmt.Errorf("fetching teams: %w", err)
		}
		all = append(all, resp.Teams...)
		if len(resp.Teams) < 250 {
			break
		}
		page++
		if page > 100 { // safety: max 25k teams
			break
		}
	}
	return all, nil
}

// GetPolicies fetches policies for a team (0 = global) with pagination.
func (c *Client) GetPolicies(ctx context.Context, teamID uint) ([]Policy, error) {
	q := url.Values{}
	oldPath := "/api/v1/fleet/global/policies"
	if teamID > 0 {
		q.Set("fleet_id", strconv.FormatUint(uint64(teamID), 10))
		oldPath = fmt.Sprintf("/api/v1/fleet/fleets/%d/policies", teamID)
	}
	all, err := c.listPolicies(ctx, q, oldPath)
	if err != nil {
		return nil, fmt.Errorf("fetching policies (team %d): %w", teamID, err)
	}
	return all, nil
}

// GetNoTeamPolicies fetches the policies that belong to Fleet's "hosts on no
// team" bucket (Fleet 5 "Unassigned", fleet_id=0). This is a different set
// from GetPolicies(0), which returns global policies. Fleet 4 also returns
// inherited_policies (the global ones, which apply to no-team hosts as well);
// those are deliberately ignored, since a no-team YAML file does not own them.
func (c *Client) GetNoTeamPolicies(ctx context.Context) ([]Policy, error) {
	all, err := c.listPolicies(ctx, url.Values{"fleet_id": {"0"}}, "/api/v1/fleet/fleets/0/policies")
	if err != nil {
		return nil, fmt.Errorf("fetching no-team policies: %w", err)
	}
	return all, nil
}

// listPolicies pages through Fleet 5's GET /policies, whose fleet_id
// parameter picks the scope, falling back to oldPath on Fleet 4, which serves
// /policies only under /api/2022-04 and keeps a path per scope under /api/v1.
func (c *Client) listPolicies(ctx context.Context, scope url.Values, oldPath string) ([]Policy, error) {
	var all []Policy
	page := 0
	for {
		q := url.Values{
			"per_page": {"250"},
			"page":     {strconv.Itoa(page)},
		}
		for k, v := range scope {
			q[k] = v
		}
		var resp policiesResponse
		if err := c.getFallback(ctx, "/api/v1/fleet/policies", oldPath, q, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Policies...)
		if len(resp.Policies) < 250 {
			break
		}
		page++
		if page > 100 { // safety: max 25k policies
			break
		}
	}
	return all, nil
}

// GetQueries fetches queries (Fleet 5 "reports"), optionally filtered by
// team, with pagination.
func (c *Client) GetQueries(ctx context.Context, teamID uint) ([]Query, error) {
	var all []Query
	page := 0
	for {
		q := url.Values{
			"per_page": {"250"},
			"page":     {strconv.Itoa(page)},
		}
		if teamID > 0 {
			q.Set("fleet_id", strconv.FormatUint(uint64(teamID), 10))
		}
		var resp queriesResponse
		if err := c.get(ctx, "/api/v1/fleet/reports", q, &resp); err != nil {
			return nil, fmt.Errorf("fetching queries (team %d): %w", teamID, err)
		}
		all = append(all, resp.Queries...)
		if len(resp.Queries) < 250 {
			break
		}
		page++
		if page > 100 { // safety: max 25k queries
			break
		}
	}
	return all, nil
}

// GetSoftware fetches managed (available_for_install) software titles for a
// team. fleet_id is always sent; see GetProfiles for why teamID 0 must not be
// omitted.
// Uses available_for_install=true to exclude detected-only titles (OS packages,
// browser extensions, etc.) and only return software deployed via Fleet/GitOps.
// Paginates to collect all results.
func (c *Client) GetSoftware(ctx context.Context, teamID uint) ([]SoftwareTitle, error) {
	var all []SoftwareTitle
	page := 0
	for {
		q := url.Values{
			"per_page":              {"250"},
			"page":                  {strconv.Itoa(page)},
			"available_for_install": {"true"},
		}
		q.Set("fleet_id", strconv.FormatUint(uint64(teamID), 10))
		var resp softwareResponse
		if err := c.get(ctx, "/api/v1/fleet/software/titles", q, &resp); err != nil {
			return nil, fmt.Errorf("fetching software (team %d): %w", teamID, err)
		}
		all = append(all, resp.SoftwareTitles...)
		if !resp.Meta.HasNextResults || len(resp.SoftwareTitles) == 0 {
			break // last page
		}
		page++
		if page > 400 { // safety: max 100k titles
			break
		}
	}
	return all, nil
}

// GetSoftwareTitleDetail fetches the full detail for a single software title,
// including script content not available in the list endpoint.
func (c *Client) GetSoftwareTitleDetail(ctx context.Context, titleID, teamID uint) (*SoftwareTitleDetail, error) {
	apiPath := fmt.Sprintf("/api/v1/fleet/software/titles/%d", titleID)
	q := url.Values{}
	if teamID > 0 {
		q.Set("fleet_id", strconv.FormatUint(uint64(teamID), 10))
	}
	var resp struct {
		SoftwareTitle SoftwareTitleDetail `json:"software_title"`
	}
	if err := c.get(ctx, apiPath, q, &resp); err != nil {
		return nil, fmt.Errorf("fetching software title %d: %w", titleID, err)
	}
	return &resp.SoftwareTitle, nil
}

var errNoSoftwarePackage = errors.New("no software package")

// detailFailureReason summarizes a title-detail failure for plan output,
// which is posted to PR comments. It never includes the server URL or the
// response body: both are server-controlled and may leak or inject markdown.
func detailFailureReason(titleID uint, err error) string {
	var httpErr *HTTPError
	var netErr net.Error
	switch {
	case errors.As(err, &httpErr):
		return fmt.Sprintf("software title %d: HTTP %d", titleID, httpErr.StatusCode)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return fmt.Sprintf("software title %d: request timed out", titleID)
	case errors.Is(err, context.Canceled):
		return fmt.Sprintf("software title %d: request canceled", titleID)
	case errors.Is(err, errNoSoftwarePackage):
		return fmt.Sprintf("software title %d has no software package", titleID)
	default:
		return fmt.Sprintf("software title %d: request failed", titleID)
	}
}

// EnrichFleetAppScripts fetches title details for FMAs that have a TitleID set
// and populates their script content. Errors are non-fatal (scripts stay empty).
func (c *Client) EnrichFleetAppScripts(ctx context.Context, apps []TeamFleetApp) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(5)
	for i := range apps {
		if apps[i].TitleID == 0 {
			continue
		}
		idx := i
		g.Go(func() error {
			detail, err := c.GetSoftwareTitleDetail(gctx, apps[idx].TitleID, apps[idx].TeamID)
			if err == nil && len(detail.Packages) == 0 {
				err = errNoSoftwarePackage
			}
			if err != nil {
				// Record that the live values are unknown: treating them as
				// "no categories" reported a change on every run. Only a
				// 403 is a permission problem; a 404 here means the title
				// went missing (e.g. mid-deploy), not a token issue.
				apps[idx].DetailUnavailable = true
				var httpErr *HTTPError
				apps[idx].DetailForbidden = errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden
				apps[idx].DetailError = detailFailureReason(apps[idx].TitleID, err)
				return nil
			}
			pkg := detail.Packages[0]
			apps[idx].InstallScript = strings.TrimSpace(pkg.InstallScript)
			apps[idx].UninstallScript = strings.TrimSpace(pkg.UninstallScript)
			apps[idx].PreInstallQuery = strings.TrimSpace(pkg.PreInstallQuery)
			apps[idx].PostInstallScript = strings.TrimSpace(pkg.PostInstallScript)
			// GET /fleets returns fleet_maintained_apps: [] for GitOps-managed
			// teams, so this endpoint is the only place the live categories
			// appear. Without them every app diffs as "categories: [] -> [X]"
			// on every run.
			apps[idx].Categories = pkg.Categories
			return nil
		})
	}
	// Enrichment is best-effort: a failed detail fetch leaves that entry
	// unenriched rather than failing the whole diff.
	_ = g.Wait()
}

// GetFleetMaintainedApps fetches Fleet's maintained-app catalog.
func (c *Client) GetFleetMaintainedApps(ctx context.Context) ([]FleetMaintainedApp, error) {
	var all []FleetMaintainedApp
	page := 0
	for {
		q := url.Values{
			"per_page": {"250"},
			"page":     {strconv.Itoa(page)},
		}
		var resp fleetMaintainedAppsResponse
		if err := c.get(ctx, "/api/v1/fleet/software/fleet_maintained_apps", q, &resp); err != nil {
			return nil, fmt.Errorf("fetching fleet maintained apps: %w", err)
		}
		all = append(all, resp.FleetMaintainedApps...)
		if !resp.Meta.HasNextResults || len(resp.FleetMaintainedApps) == 0 {
			break
		}
		page++
		if page > 400 { // safety: max 100k catalog entries
			break
		}
	}
	return all, nil
}

// GetLabels fetches all labels with pagination.
func (c *Client) GetLabels(ctx context.Context) ([]Label, error) {
	var all []Label
	page := 0
	for {
		q := url.Values{
			"per_page":            {"250"},
			"page":                {strconv.Itoa(page)},
			"include_host_counts": {"true"},
		}
		var resp labelsResponse
		if err := c.get(ctx, "/api/v1/fleet/labels", q, &resp); err != nil {
			return nil, fmt.Errorf("fetching labels: %w", err)
		}
		all = append(all, resp.Labels...)
		if len(resp.Labels) < 250 {
			break
		}
		page++
		if page > 100 { // safety: max 25k labels
			break
		}
	}
	return all, nil
}

// GetProfiles fetches MDM profiles for a team with pagination. fleet_id is
// always sent: Fleet reads teamID 0 as the "hosts on no team" bucket, whereas
// omitting the parameter returns every team's profiles.
func (c *Client) GetProfiles(ctx context.Context, teamID uint) ([]Profile, error) {
	var all []Profile
	page := 0
	for {
		q := url.Values{
			"per_page": {"250"},
			"page":     {strconv.Itoa(page)},
		}
		q.Set("fleet_id", strconv.FormatUint(uint64(teamID), 10))
		var resp profilesResponse
		if err := c.get(ctx, "/api/v1/fleet/configuration_profiles", q, &resp); err != nil {
			return nil, fmt.Errorf("fetching profiles (team %d): %w", teamID, err)
		}
		all = append(all, resp.Profiles...)
		if !resp.Meta.HasNextResults || len(resp.Profiles) == 0 {
			break
		}
		page++
		if page > 100 { // safety: max 25k profiles
			break
		}
	}
	return all, nil
}

// GetProfileContent downloads a configuration profile's contents via
// GET /configuration_profiles/:uuid?alt=media, the same download convention
// the scripts endpoint uses.
//
// The returned bytes are the profile as Fleet stores it, which means any
// $FLEET_* variables in the source file have already been substituted. Callers
// must not echo this into output: profiles carry certificates and secrets.
func (c *Client) GetProfileContent(ctx context.Context, profileUUID string) (string, error) {
	if profileUUID == "" {
		return "", fmt.Errorf("empty profile UUID")
	}
	u := fmt.Sprintf("%s/api/v1/fleet/configuration_profiles/%s?alt=media",
		c.baseURL, url.PathEscape(profileUUID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", &HTTPError{StatusCode: resp.StatusCode, URL: u, Body: string(body)}
	}

	// Read one byte past the cap so an oversized profile is an error rather
	// than silently truncated content, which would diff as a pile of removed
	// keys against the complete local file.
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxProfileContentSize+1))
	if err != nil {
		return "", fmt.Errorf("reading profile %s: %w", profileUUID, err)
	}
	if int64(len(content)) > maxProfileContentSize {
		return "", fmt.Errorf("profile %s exceeds %d bytes", profileUUID, maxProfileContentSize)
	}
	return string(content), nil
}

// EnrichProfileContents downloads content for the given profiles in parallel
// and populates Content. Errors are non-fatal: a profile whose content cannot
// be read simply keeps an empty Content, and the diff falls back to reporting
// that it changed without naming keys.
func (c *Client) EnrichProfileContents(ctx context.Context, profiles []Profile) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(5)
	for i := range profiles {
		if profiles[i].ProfileUUID == "" {
			continue
		}
		idx := i
		g.Go(func() error {
			content, err := c.GetProfileContent(gctx, profiles[idx].ProfileUUID)
			if err != nil {
				return nil
			}
			profiles[idx].Content = content
			return nil
		})
	}
	// Best-effort: a failed download leaves that profile without content.
	_ = g.Wait()
}

// GetScripts fetches scripts for a team with pagination. fleet_id is always
// sent; see GetProfiles for why teamID 0 must not be omitted.
func (c *Client) GetScripts(ctx context.Context, teamID uint) ([]Script, error) {
	var all []Script
	page := 0
	for {
		q := url.Values{
			"per_page": {"250"},
			"page":     {strconv.Itoa(page)},
		}
		q.Set("fleet_id", strconv.FormatUint(uint64(teamID), 10))
		var resp scriptsResponse
		if err := c.get(ctx, "/api/v1/fleet/scripts", q, &resp); err != nil {
			return nil, fmt.Errorf("fetching scripts (team %d): %w", teamID, err)
		}
		all = append(all, resp.Scripts...)
		if !resp.Meta.HasNextResults || len(resp.Scripts) == 0 {
			break
		}
		page++
		if page > 100 { // safety: max 25k scripts
			break
		}
	}
	return all, nil
}

// EnrichScriptContents fetches the content for each script by ID using the
// download endpoint (?alt=media) and populates the Content field.
// Errors are non-fatal (content stays empty).
func (c *Client) EnrichScriptContents(ctx context.Context, scripts []Script) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(5)
	for i := range scripts {
		if scripts[i].ID == 0 {
			continue
		}
		idx := i
		g.Go(func() error {
			content, err := c.getScriptContent(gctx, scripts[idx].ID)
			if err != nil {
				return nil // non-fatal
			}
			scripts[idx].Content = strings.TrimSpace(content)
			return nil
		})
	}
	// Enrichment is best-effort: a failed detail fetch leaves that entry
	// unenriched rather than failing the whole diff.
	_ = g.Wait()
}

// getScriptContent downloads script content via GET /api/v1/fleet/scripts/:id?alt=media.
func (c *Client) getScriptContent(ctx context.Context, scriptID uint) (string, error) {
	u := fmt.Sprintf("%s/api/v1/fleet/scripts/%d?alt=media", c.baseURL, scriptID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d fetching script %d", resp.StatusCode, scriptID)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB limit
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// FetchAll concurrently fetches the complete Fleet state. Uses errgroup for
// parallel requests. If fetchGlobal is true, also fetches global config,
// policies, and queries (for default.yml diffing).
func (c *Client) FetchAll(ctx context.Context, opts ...FetchOptions) (*FleetState, error) {
	state := &FleetState{}
	var o FetchOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	wantGlobal := o.Global

	teams, err := c.GetTeams(ctx)
	if err != nil {
		return nil, err
	}

	labels, err := c.GetLabels(ctx)
	if err != nil {
		return nil, err
	}
	state.Labels = labels

	fleetMaintainedCatalog, err := c.GetFleetMaintainedApps(ctx)
	if err != nil {
		if !isPermissionError(err) {
			return nil, err
		}
		fleetMaintainedCatalog = nil
	}
	state.FleetMaintainedCatalog = fleetMaintainedCatalog

	// Fetch per-team resources concurrently
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(5)

	// Local variables for global results; assigned to state after g.Wait().
	var (
		globalConfig   map[string]any
		globalPolicies []Policy
		globalQueries  []Query
	)

	// Fetch global config/policies/queries in parallel with team resources
	if wantGlobal {
		g.Go(func() error {
			cfg, err := c.GetConfig(gctx)
			if err != nil {
				return err
			}
			if err := c.AddMovedConfig(gctx, cfg); err != nil {
				return err
			}
			globalConfig = cfg
			return nil
		})
		g.Go(func() error {
			policies, err := c.GetPolicies(gctx, 0)
			if err != nil {
				return err
			}
			globalPolicies = policies
			return nil
		})
		g.Go(func() error {
			queries, err := c.GetQueries(gctx, 0)
			if err != nil {
				return err
			}
			globalQueries = queries
			return nil
		})
	}

	// noTeam is written only by the goroutines below, then attached to state
	// after g.Wait().
	var noTeam *NoTeam
	if o.NoTeam {
		noTeam = &NoTeam{}
		g.Go(func() error {
			policies, err := c.GetNoTeamPolicies(gctx)
			if err != nil {
				if !isPermissionError(err) {
					return err
				}
				noTeam.PoliciesUnavailable = refusedStatus(err)
				return nil
			}
			noTeam.Policies = policies
			return nil
		})
		g.Go(func() error {
			profiles, err := c.GetProfiles(gctx, 0)
			if err != nil {
				if !isPermissionError(err) {
					return err
				}
				noTeam.ProfilesUnavailable = refusedStatus(err)
				return nil
			}
			noTeam.Profiles = profiles
			return nil
		})
		g.Go(func() error {
			scripts, err := c.GetScripts(gctx, 0)
			if err != nil {
				if !isPermissionError(err) {
					return err
				}
				noTeam.ScriptsUnavailable = refusedStatus(err)
				return nil
			}
			noTeam.Scripts = scripts
			return nil
		})
	}

	// teamPartials holds per-goroutine results indexed by team slot.
	// Each field is written by exactly one goroutine, so there is no data race.
	type teamPartial struct {
		policies            []Policy
		queries             []Query
		profiles            []Profile
		profilesUnavailable int
		softwareTitles      []SoftwareTitle
		softwareUnavailable int
		scripts             []Script
		scriptsUnavailable  int
	}
	teamPartials := make([]teamPartial, len(teams))

	teamResults := make([]Team, len(teams))
	for i, t := range teams {
		teamResults[i] = t
		idx := i
		teamID := t.ID

		g.Go(func() error {
			policies, err := c.GetPolicies(gctx, teamID)
			if err != nil {
				return err
			}
			teamPartials[idx].policies = policies
			return nil
		})

		g.Go(func() error {
			queries, err := c.GetQueries(gctx, teamID)
			if err != nil {
				return err
			}
			teamPartials[idx].queries = queries
			return nil
		})

		g.Go(func() error {
			profiles, err := c.GetProfiles(gctx, teamID)
			if err != nil {
				if !isPermissionError(err) {
					return err
				}
				teamPartials[idx].profilesUnavailable = refusedStatus(err)
				profiles = nil
			}
			teamPartials[idx].profiles = profiles
			return nil
		})

		g.Go(func() error {
			softwareTitles, err := c.GetSoftware(gctx, teamID)
			if err != nil {
				if !isPermissionError(err) {
					return err
				}
				teamPartials[idx].softwareUnavailable = refusedStatus(err)
				softwareTitles = nil
			}
			teamPartials[idx].softwareTitles = softwareTitles
			return nil
		})

		g.Go(func() error {
			scripts, err := c.GetScripts(gctx, teamID)
			if err != nil {
				if !isPermissionError(err) {
					return err
				}
				teamPartials[idx].scriptsUnavailable = refusedStatus(err)
				scripts = nil
			}
			teamPartials[idx].scripts = scripts
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	// Assign global results after all goroutines have completed.
	if wantGlobal {
		state.Config = globalConfig
		state.GlobalPolicies = globalPolicies
		state.GlobalQueries = globalQueries
	}

	// Assign per-team partial results.
	for i := range teamResults {
		p := &teamPartials[i]
		teamResults[i].Policies = p.policies
		teamResults[i].Queries = p.queries
		teamResults[i].Profiles = p.profiles
		teamResults[i].ProfilesUnavailable = p.profilesUnavailable
		teamResults[i].SoftwareTitles = p.softwareTitles
		teamResults[i].SoftwareUnavailable = p.softwareUnavailable
		teamResults[i].Scripts = p.scripts
		teamResults[i].ScriptsUnavailable = p.scriptsUnavailable
	}

	if noTeam != nil {
		if noTeam.ScriptsUnavailable == 0 && len(noTeam.Scripts) > 0 {
			c.EnrichScriptContents(ctx, noTeam.Scripts)
		}
		state.NoTeam = noTeam
	}

	// Enrich script contents (second pass, needs script IDs from first pass)
	for i := range teamResults {
		if teamResults[i].ScriptsUnavailable == 0 && len(teamResults[i].Scripts) > 0 {
			c.EnrichScriptContents(ctx, teamResults[i].Scripts)
		}
	}

	state.Teams = teamResults
	return state, nil
}
