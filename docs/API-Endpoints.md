# API Endpoints

All read-only. fleet-plan never writes to your Fleet server.

| Method | Endpoint | Purpose |
|--------|----------|---------|
| `GET` | `/api/v1/fleet/config` | Global config (org_settings, agent_options, controls) |
| `GET` | `/api/v1/fleet/certificate_authorities` | CA list, to find the NDES SCEP proxy (CAs are no longer in `/config`) |
| `GET` | `/api/v1/fleet/certificate_authorities/{id}` | NDES SCEP proxy `url`, `admin_url`, `username` (password is write-only) |
| `GET` | `/api/v1/fleet/setup_experience/eula/metadata` | Uploaded EULA file name (404 when none is uploaded) |
| `GET` | `/api/v1/fleet/fleets` | Team (fleet) list + embedded software config + team settings (`webhook_settings`, `host_expiry_settings`, `integrations`, `features`) |
| `GET` | `/api/v1/fleet/labels` | Label definitions (diffed against `default.yml` labels), validation, and host counts |
| `GET` | `/api/v1/fleet/policies?fleet_id={id}` | Per-team policies. Fleet 4 fallback on 404/410: `/api/v1/fleet/fleets/{id}/policies` |
| `GET` | `/api/v1/fleet/policies` | Global policies (when default.yml parsed). Fleet 4 fallback: `/api/v1/fleet/global/policies` |
| `GET` | `/api/v1/fleet/policies?fleet_id=0` | Policies for hosts on no team / Unassigned (when the repo has a no-team file). Fleet 4 fallback: `/api/v1/fleet/fleets/0/policies` |
| `GET` | `/api/v1/fleet/reports` | Per-team and global queries (reports) |
| `GET` | `/api/v1/fleet/configuration_profiles` | MDM configuration profiles (list includes each profile's checksum and label scoping) |
| `GET` | `/api/v1/fleet/configuration_profiles/{uuid}?alt=media` | Profile content, for key-level diffing (only when the checksum differs) |
| `GET` | `/api/v1/fleet/software/titles` | Managed software titles (paginated) |
| `GET` | `/api/v1/fleet/software/fleet_maintained_apps` | Fleet-maintained app catalog (paginated) |
| `GET` | `/api/v1/fleet/scripts` | Team scripts for line-count diff (paginated) |
| `GET` | `/api/v1/fleet/scripts/{id}?alt=media` | Script content download |
| `GET` | `/api/v1/fleet/software/titles/{id}` | Software title detail: install/uninstall scripts and categories for Fleet-maintained apps. `/fleets` can carry these, but returns an empty `fleet_maintained_apps` in practice, so the apps are inferred from software titles and enriched here. **A `gitops` role token gets 403 here**, in which case categories and scripts are reported as not diffed rather than compared against an unknown value |

Global endpoints (`/config`, `/certificate_authorities`, `/setup_experience/eula/metadata`, `/policies` without `fleet_id`, `/reports` without `fleet_id`) are only called when `default.yml` defines global sections.

The "hosts on no team" bucket is fetched only when the repo has a no-team file (`teams/no-team.yml` or `fleets/unassigned.yml`). Its resources live behind `fleet_id=0` on `/configuration_profiles`, `/scripts`, and `/policies` — note that `/policies` without `fleet_id` (global) is a *different* set. Fleet does not report configured software for this bucket, so software is not diffed there.

Fleet 5 compatibility: every call uses the Fleet 5 path, `fleet_id` parameter, and response keys (`fleets`, `reports`, `fleet_id`, software title `packages`/`app_store_apps`), all of which Fleet 4.96 already serves. Only policies need a Fleet 4 fallback, because Fleet 4 has no `GET /api/v1/fleet/policies`.

HTTPS enforced unless `FLEET_PLAN_INSECURE=1`.
