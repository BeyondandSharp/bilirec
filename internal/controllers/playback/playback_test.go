package playback

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/services/playprogress"
	jwtware "github.com/gofiber/contrib/v3/jwt"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	jwtlib "github.com/golang-jwt/jwt/v5"
	"go.uber.org/fx/fxtest"
	"golang.org/x/crypto/bcrypt"
)

const testPlaybackJWTSecret = "playback-test-secret"

func newTestPlaybackService(t *testing.T, maxEntries int) *playprogress.Service {
	t.Helper()
	lc := fxtest.NewLifecycle(t)
	svc := playprogress.NewService(lc, &config.Config{
		DatabaseDir:                t.TempDir(),
		PlaybackProgressMaxEntries: maxEntries,
	}, nil)
	lc.RequireStart()
	t.Cleanup(lc.RequireStop)
	return svc
}

func newPlaybackApp(t *testing.T, svc *playprogress.Service, withJWT bool) *fiber.App {
	t.Helper()
	app := fiber.New()
	if withJWT {
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{Key: []byte(testPlaybackJWTSecret)},
			Extractor:  extractors.FromAuthHeader("Bearer"),
			ErrorHandler: func(c fiber.Ctx, _ error) error {
				return c.Status(fiber.StatusUnauthorized).SendString("unauthorized")
			},
		}))
	}
	NewController(app, svc)
	return app
}

func playbackRequest(t *testing.T, app *fiber.App, method, target, body, token string, wantStatus int) []byte {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	}
	if token != "" {
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: status = %d, want %d (body %s)", method, target, resp.StatusCode, wantStatus, raw)
	}
	return raw
}

func progressTarget(path string) string {
	return "/playback/progress?path=" + url.QueryEscape(path)
}

func decodeSaveResponse(t *testing.T, raw []byte) SaveProgressResponse {
	t.Helper()
	var resp SaveProgressResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid save response: %v (%s)", err, raw)
	}
	return resp
}

func decodeProgressResponse(t *testing.T, raw []byte) ProgressResponse {
	t.Helper()
	var resp ProgressResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid progress response: %v (%s)", err, raw)
	}
	return resp
}

// withNoAuth switches the global read-only config to "REST auth disabled" for
// the duration of the test.
func withNoAuth(t *testing.T) {
	t.Helper()
	old := config.ReadOnly
	config.ReadOnly = config.NewGlobalReadOnlyForTest(false, 0)
	t.Cleanup(func() { config.ReadOnly = old })
}

// withAuth switches the global read-only config to admin+viewer RBAC.
func withAuth(t *testing.T) {
	t.Helper()
	adminHash, err := bcrypt.GenerateFromPassword([]byte("adminpass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	viewerHash, err := bcrypt.GenerateFromPassword([]byte("viewerpass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	old := config.ReadOnly
	config.ReadOnly = config.NewGlobalReadOnlyWithAuthForTest(
		"admin", string(adminHash), "viewer", string(viewerHash), testPlaybackJWTSecret,
	)
	t.Cleanup(func() { config.ReadOnly = old })
}

func mintPlaybackJWT(t *testing.T, role string) string {
	t.Helper()
	claims := jwtlib.MapClaims{
		"name": "test-" + role,
		"iat":  time.Now().Unix(),
		"exp":  time.Now().Add(time.Hour).Unix(),
		"iss":  "bilirec",
		"role": role,
	}
	token := jwtlib.NewWithClaims(jwtlib.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(testPlaybackJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestPlaybackProgressAPI(t *testing.T) {
	withNoAuth(t)
	svc := newTestPlaybackService(t, 30)
	app := newPlaybackApp(t, svc, false)

	// No record -> 404.
	playbackRequest(t, app, http.MethodGet, progressTarget("room/2026/a.flv"), "", "", http.StatusNotFound)

	// Missing or invalid path query -> 400.
	playbackRequest(t, app, http.MethodGet, "/playback/progress", "", "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodGet, progressTarget("/etc/passwd"), "", "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodDelete, "/playback/progress", "", "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodDelete, progressTarget("../escape.flv"), "", "", http.StatusBadRequest)

	// Save -> 200 {"saved":true}.
	raw := playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/2026/a.flv","positionSec":12.5,"durationSec":100}`, "", http.StatusOK)
	if got := decodeSaveResponse(t, raw); !got.Saved {
		t.Fatalf("PUT response = %s, want saved true", raw)
	}
	if !strings.Contains(string(raw), `"saved":true`) {
		t.Fatalf("PUT response body = %s, want saved key", raw)
	}

	// Read it back with the frozen response shape.
	raw = playbackRequest(t, app, http.MethodGet, progressTarget("room/2026/a.flv"), "", "", http.StatusOK)
	progress := decodeProgressResponse(t, raw)
	if progress.Path != "room/2026/a.flv" || progress.PositionSec != 12.5 || progress.DurationSec != 100 || progress.UpdatedAtMs <= 0 {
		t.Fatalf("GET response = %+v", progress)
	}

	// durationSec may be omitted (0 = unknown).
	raw = playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/nodur.flv","positionSec":10}`, "", http.StatusOK)
	if got := decodeSaveResponse(t, raw); !got.Saved {
		t.Fatalf("PUT without duration = %s, want saved true", raw)
	}
	raw = playbackRequest(t, app, http.MethodGet, progressTarget("room/nodur.flv"), "", "", http.StatusOK)
	if got := decodeProgressResponse(t, raw); got.DurationSec != 0 || got.PositionSec != 10 {
		t.Fatalf("GET without duration = %+v", got)
	}

	// Invalid bodies and values -> 400.
	playbackRequest(t, app, http.MethodPut, "/playback/progress", `{`, "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/x.flv","positionSec":-1,"durationSec":100}`, "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/x.flv","positionSec":1,"durationSec":-1}`, "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"../escape.flv","positionSec":1,"durationSec":100}`, "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"","positionSec":1,"durationSec":100}`, "", http.StatusBadRequest)
	playbackRequest(t, app, http.MethodGet, progressTarget("room/x.flv"), "", "", http.StatusNotFound)

	// Watched position: 200 {"saved":false} and the record is removed.
	raw = playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/2026/a.flv","positionSec":98,"durationSec":100}`, "", http.StatusOK)
	if got := decodeSaveResponse(t, raw); got.Saved {
		t.Fatalf("watched PUT response = %s, want saved false", raw)
	}
	playbackRequest(t, app, http.MethodGet, progressTarget("room/2026/a.flv"), "", "", http.StatusNotFound)

	// DELETE -> 204, idempotent.
	playbackRequest(t, app, http.MethodDelete, progressTarget("room/nodur.flv"), "", "", http.StatusNoContent)
	playbackRequest(t, app, http.MethodGet, progressTarget("room/nodur.flv"), "", "", http.StatusNotFound)
	playbackRequest(t, app, http.MethodDelete, progressTarget("room/nodur.flv"), "", "", http.StatusNoContent)

	// Paths with spaces and non-ASCII characters survive query encoding.
	const unicodePath = "房间/视频 1.flv"
	body, err := json.Marshal(SaveProgressRequest{Path: unicodePath, PositionSec: 5, DurationSec: 100})
	if err != nil {
		t.Fatal(err)
	}
	raw = playbackRequest(t, app, http.MethodPut, "/playback/progress", string(body), "", http.StatusOK)
	if !decodeSaveResponse(t, raw).Saved {
		t.Fatalf("unicode PUT failed: %s", raw)
	}
	raw = playbackRequest(t, app, http.MethodGet, progressTarget(unicodePath), "", "", http.StatusOK)
	if got := decodeProgressResponse(t, raw); got.Path != unicodePath {
		t.Fatalf("unicode GET = %+v", got)
	}
	playbackRequest(t, app, http.MethodDelete, progressTarget(unicodePath), "", "", http.StatusNoContent)
}

func TestPlaybackProgressAPIDisabled(t *testing.T) {
	withNoAuth(t)
	svc := newTestPlaybackService(t, 0)
	app := newPlaybackApp(t, svc, false)

	raw := playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/a.flv","positionSec":10,"durationSec":100}`, "", http.StatusOK)
	if got := decodeSaveResponse(t, raw); got.Saved {
		t.Fatalf("PUT with capacity 0 = %s, want saved false", raw)
	}
	playbackRequest(t, app, http.MethodGet, progressTarget("room/a.flv"), "", "", http.StatusNotFound)
	playbackRequest(t, app, http.MethodDelete, progressTarget("room/a.flv"), "", "", http.StatusNoContent)
	// Invalid input is still rejected while memory is disabled.
	playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"../escape.flv","positionSec":10,"durationSec":100}`, "", http.StatusBadRequest)
}

func TestPlaybackProgressAPIAuth(t *testing.T) {
	withAuth(t)
	svc := newTestPlaybackService(t, 30)
	app := newPlaybackApp(t, svc, true)

	adminToken := mintPlaybackJWT(t, "admin")
	viewerToken := mintPlaybackJWT(t, "viewer")
	guestToken := mintPlaybackJWT(t, "guest")

	// Missing token: JWT middleware rejects every method with 401.
	playbackRequest(t, app, http.MethodGet, progressTarget("room/a.flv"), "", "", http.StatusUnauthorized)
	playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/a.flv","positionSec":1,"durationSec":100}`, "", http.StatusUnauthorized)
	playbackRequest(t, app, http.MethodDelete, progressTarget("room/a.flv"), "", "", http.StatusUnauthorized)

	// Viewer can read, save and delete.
	body := `{"path":"room/viewer.flv","positionSec":10,"durationSec":100}`
	raw := playbackRequest(t, app, http.MethodPut, "/playback/progress", body, viewerToken, http.StatusOK)
	if !decodeSaveResponse(t, raw).Saved {
		t.Fatalf("viewer PUT failed: %s", raw)
	}
	raw = playbackRequest(t, app, http.MethodGet, progressTarget("room/viewer.flv"), "", viewerToken, http.StatusOK)
	if got := decodeProgressResponse(t, raw); got.Path != "room/viewer.flv" || got.PositionSec != 10 {
		t.Fatalf("viewer GET = %+v", got)
	}
	playbackRequest(t, app, http.MethodDelete, progressTarget("room/viewer.flv"), "", viewerToken, http.StatusNoContent)
	playbackRequest(t, app, http.MethodGet, progressTarget("room/viewer.flv"), "", viewerToken, http.StatusNotFound)

	// Admin is allowed too.
	raw = playbackRequest(t, app, http.MethodPut, "/playback/progress",
		`{"path":"room/admin.flv","positionSec":20,"durationSec":100}`, adminToken, http.StatusOK)
	if !decodeSaveResponse(t, raw).Saved {
		t.Fatalf("admin PUT failed: %s", raw)
	}
	raw = playbackRequest(t, app, http.MethodGet, progressTarget("room/admin.flv"), "", adminToken, http.StatusOK)
	if got := decodeProgressResponse(t, raw); got.PositionSec != 20 {
		t.Fatalf("admin GET = %+v", got)
	}
	playbackRequest(t, app, http.MethodDelete, progressTarget("room/admin.flv"), "", adminToken, http.StatusNoContent)

	// Other roles are forbidden.
	playbackRequest(t, app, http.MethodGet, progressTarget("room/admin.flv"), "", guestToken, http.StatusForbidden)
	playbackRequest(t, app, http.MethodPut, "/playback/progress", body, guestToken, http.StatusForbidden)
	playbackRequest(t, app, http.MethodDelete, progressTarget("room/admin.flv"), "", guestToken, http.StatusForbidden)
}
