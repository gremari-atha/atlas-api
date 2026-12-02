package portal_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/media"
	"atlas-api/internal/modules/tenant"
	"atlas-api/internal/scheduler"
	"atlas-api/internal/testenv"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/hibiken/asynq"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

type mediaFixture struct {
	*portalFixture
	handler *media.Handler
	dir     string
}

func newMediaFixture(t *testing.T) *mediaFixture {
	f := newPortalFixture(t)
	dir := t.TempDir()
	h, err := media.NewHandler(f.pool, dir)
	if err != nil {
		t.Fatal(err)
	}
	h.RegisterRoutes(f.routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	return &mediaFixture{portalFixture: f, handler: h, dir: dir}
}

func (f *mediaFixture) upload(data []byte, name string) *httptest.ResponseRecorder {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		f.t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		f.t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/media", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "VC "+f.token)
	req.Header.Set("x-tenant-id", "portal_http")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w
}

func TestMediaUploadReencodesAndServesOnlyKnownImage(t *testing.T) {
	f := newMediaFixture(t)
	img := image.NewNRGBA(image.Rect(0, 0, 2000, 1000))
	for y := 0; y < 1000; y++ {
		for x := 0; x < 2000; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, A: 128})
		}
	}
	var input bytes.Buffer
	if err := png.Encode(&input, img); err != nil {
		t.Fatal(err)
	}
	w := f.upload(input.Bytes(), "synthetic-transparent.png")
	if w.Code != 201 {
		t.Fatalf("valid Media upload failed: %d %s", w.Code, w.Body.String())
	}
	var result struct {
		Data struct {
			ID            string `json:"id"`
			URL           string `json:"url"`
			Width, Height int
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.ID == "" || result.Data.Width != 1600 || result.Data.Height != 800 {
		t.Fatalf("unexpected optimized dimensions: %+v", result.Data)
	}
	req := httptest.NewRequest(http.MethodGet, result.Data.URL, nil)
	served := httptest.NewRecorder()
	f.router.ServeHTTP(served, req)
	if served.Code != 200 || served.Header().Get("Content-Type") != "image/png" || served.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("known optimized image not safely served")
	}
	decoded, _, err := image.Decode(bytes.NewReader(served.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, alpha := decoded.At(800, 400).RGBA()
	if alpha < 32000 || alpha > 34000 {
		t.Fatalf("alpha lost during resize: %d", alpha)
	}
	if bytes.Equal(input.Bytes(), served.Body.Bytes()) {
		t.Fatal("image was not reencoded")
	}
}

func TestMediaParallelQuotaCountsUploadingAndDeleting(t *testing.T) {
	f := newMediaFixture(t)
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.media_asset(id,state,storage_key,original_name,upload_deadline)
		SELECT md5('synthetic-'||n)::uuid,CASE WHEN n%2=0 THEN 'uploading' ELSE 'deleting' END,'synthetic-'||n,'synthetic',NOW()+INTERVAL '1 hour' FROM generate_series(1,99) n`); err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	if err := png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	statuses := make(chan int, 2)
	var group sync.WaitGroup
	for i := 0; i < 2; i++ {
		group.Add(1)
		go func() { defer group.Done(); <-start; statuses <- f.upload(input.Bytes(), "small.png").Code }()
	}
	close(start)
	group.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[201] != 1 || counts[409] != 1 {
		t.Fatalf("parallel quota must accept exactly 100th asset: %v", counts)
	}
}

func TestMediaJPEGOrientationAndMetadataRemoval(t *testing.T) {
	f := newMediaFixture(t)
	img := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 80; x++ {
			c := color.NRGBA{R: 255, A: 255}
			if x >= 40 {
				c = color.NRGBA{G: 255, A: 255}
			}
			if y >= 20 {
				c = color.NRGBA{B: 255, A: 255}
				if x >= 40 {
					c = color.NRGBA{R: 255, G: 255, A: 255}
				}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	var original bytes.Buffer
	if err := jpeg.Encode(&original, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	for i, expected := range []color.NRGBA{{R: 255}, {G: 255}, {R: 255, G: 255}, {B: 255}, {R: 255}, {B: 255}, {R: 255, G: 255}, {G: 255}} {
		orientation := i + 1
		tiff := make([]byte, 26)
		copy(tiff, "II")
		binary.LittleEndian.PutUint16(tiff[2:], 42)
		binary.LittleEndian.PutUint32(tiff[4:], 8)
		binary.LittleEndian.PutUint16(tiff[8:], 1)
		binary.LittleEndian.PutUint16(tiff[10:], 0x112)
		binary.LittleEndian.PutUint16(tiff[12:], 3)
		binary.LittleEndian.PutUint32(tiff[14:], 1)
		binary.LittleEndian.PutUint16(tiff[18:], uint16(orientation))
		data := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, 34}, []byte("Exif\x00\x00")...)
		data = append(data, tiff...)
		data = append(data, original.Bytes()[2:]...)
		w := f.upload(data, "oriented.jpg")
		if w.Code != 201 {
			t.Fatalf("orientation%d upload failed: %d", orientation, w.Code)
		}
		var result struct {
			Data struct {
				URL string `json:"url"`
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal("bad upload JSON")
		}
		served := httptest.NewRecorder()
		f.router.ServeHTTP(served, httptest.NewRequest("GET", result.Data.URL, nil))
		decoded, _, err := image.Decode(bytes.NewReader(served.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		width, height := 80, 40
		if orientation >= 5 {
			width, height = 40, 80
		}
		if decoded.Bounds().Dx() != width || decoded.Bounds().Dy() != height {
			t.Fatalf("orientation%d not applied", orientation)
		}
		actual := color.NRGBAModel.Convert(decoded.At(10, 10)).(color.NRGBA)
		for _, delta := range []int{int(actual.R) - int(expected.R), int(actual.G) - int(expected.G), int(actual.B) - int(expected.B)} {
			if delta > 30 || delta < -30 {
				t.Fatalf("orientation%d wrong top-left quadrant: %+v", orientation, actual)
			}
		}
		if bytes.Contains(served.Body.Bytes(), []byte("Exif")) {
			t.Fatal("EXIF metadata was retained")
		}
	}
}

func TestMediaRejectsInvalidContentAndEnforcesUploadLimits(t *testing.T) {
	f := newMediaFixture(t)
	var tiny bytes.Buffer
	if err := png.Encode(&tiny, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	oversizedPixels := append([]byte(nil), tiny.Bytes()...)
	binary.BigEndian.PutUint32(oversizedPixels[16:], 5000)
	binary.BigEndian.PutUint32(oversizedPixels[20:], 4001)
	binary.BigEndian.PutUint32(oversizedPixels[29:], crc32.ChecksumIEEE(oversizedPixels[12:29]))
	for _, tc := range []struct {
		name string
		data []byte
		want int
	}{
		{"fake.png", []byte(`<svg><script>alert(1)</script></svg>`), 422},
		{"corrupt.jpg", []byte{0xff, 0xd8, 0xff, 0xd9}, 422},
		{"../escape.png", tiny.Bytes(), 422},
		{"pixels.png", oversizedPixels, 422},
		{"large.png", append(tiny.Bytes(), make([]byte, 5*1024*1024+1-tiny.Len())...), 413},
	} {
		if w := f.upload(tc.data, tc.name); w.Code != tc.want {
			t.Fatalf("%s got%d want%d", tc.name, w.Code, tc.want)
		}
	}
	boundary := append(append([]byte(nil), tiny.Bytes()...), make([]byte, 5*1024*1024-tiny.Len())...)
	if w := f.upload(boundary, "exactly-five-mb.png"); w.Code != 201 {
		t.Fatalf("5MB boundary rejected: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/_portal-media/../../go.mod", "/_portal-media/not-an-id.png", "/_portal-media/00000000-0000-0000-0000-000000000001.svg"} {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 404 {
			t.Fatal("arbitrary file path served")
		}
	}
}

func TestMediaDeleteProtectsReferencesAndSurvivesRestart(t *testing.T) {
	f := newMediaFixture(t)
	var input bytes.Buffer
	if err := png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	w := f.upload(input.Bytes(), "logo.png")
	if w.Code != 201 {
		t.Fatal("upload failed")
	}
	var result struct {
		Data struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		}
	}
	if json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatal("invalid upload")
	}
	f.tenantRequest("PUT", `{"slug":"media-shop","logo_media_id":"`+result.Data.ID+`","revision":0}`, 200)
	remove := func(want int) {
		req := httptest.NewRequest("DELETE", "/media/"+result.Data.ID, nil)
		req.Header.Set("Authorization", "VC "+f.token)
		req.Header.Set("x-tenant-id", "portal_http")
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("delete got%d want%d: %s", w.Code, want, w.Body.String())
		}
	}
	remove(409)
	// A new handler is a process-lifecycle boundary over the same persistent dir.
	restarted, err := media.NewHandler(f.pool, f.dir)
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	restarted.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	f.router = router
	served := httptest.NewRecorder()
	f.router.ServeHTTP(served, httptest.NewRequest("GET", result.Data.URL, nil))
	if served.Code != 200 {
		t.Fatal("Media file disappeared across restart")
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.portal_config SET logo_media_id=NULL`); err != nil {
		t.Fatal(err)
	}
	remove(204)
	if _, err := os.Stat(filepath.Join(f.dir, "files", strings.TrimPrefix(result.Data.URL, "/_portal-media/"))); !os.IsNotExist(err) {
		t.Fatal("deleted Media file remained")
	}
}

func TestMediaRecoveryCleansStaleWorkWithoutDroppingReadyFiles(t *testing.T) {
	f := newMediaFixture(t)
	var input bytes.Buffer
	if err := png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	w := f.upload(input.Bytes(), "keep.png")
	if w.Code != 201 {
		t.Fatal("upload failed")
	}
	var saved struct {
		Data struct {
			URL string `json:"url"`
		}
	}
	if json.Unmarshal(w.Body.Bytes(), &saved) != nil {
		t.Fatal("bad JSON")
	}
	id := "00000000-0000-0000-0000-000000000099"
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.media_asset(id,state,storage_key,original_name,upload_deadline) VALUES($1,'uploading',$2,'stale',NOW()-INTERVAL '1 hour')`, id, id+".png"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO master.media_locator(id,tenant_id,storage_key) VALUES($1,'portal_http',$2)`, id, id+".png"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(f.dir, "tmp", id), filepath.Join(f.dir, "files", id+".png"), filepath.Join(f.dir, "files", "00000000-0000-0000-0000-000000000088.png")} {
		if err := os.WriteFile(path, []byte("synthetic-orphan"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	restarted, err := media.NewHandler(f.pool, f.dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := restarted.Recover(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(f.dir, "tmp", id), filepath.Join(f.dir, "files", id+".png"), filepath.Join(f.dir, "files", "00000000-0000-0000-0000-000000000088.png")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("stale/orphan file survived repeated recovery")
		}
	}
	served := httptest.NewRecorder()
	f.router.ServeHTTP(served, httptest.NewRequest("GET", saved.Data.URL, nil))
	if served.Code != 200 {
		t.Fatal("recovery removed valid ready Media")
	}
}

func TestMediaWebPAndTenantCollectionIsolation(t *testing.T) {
	f := newMediaFixture(t)
	// Synthetic8x4 translucent-red lossless WebP, generated by ImageMagick.
	input, err := base64.StdEncoding.DecodeString("UklGRhwAAABXRUJQVlA4TA8AAAAvB8AAEAcQ/Y8CBiKi/wEA")
	if err != nil {
		t.Fatal(err)
	}
	w := f.upload(input, "alpha.webp")
	if w.Code != 201 {
		t.Fatalf("WebP upload failed: %d %s", w.Code, w.Body.String())
	}
	var saved struct{ Data media.Asset }
	if json.Unmarshal(w.Body.Bytes(), &saved) != nil {
		t.Fatal("invalid JSON")
	}
	served := httptest.NewRecorder()
	f.router.ServeHTTP(served, httptest.NewRequest("GET", saved.Data.URL, nil))
	img, _, err := image.Decode(bytes.NewReader(served.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, a := img.At(2, 2).RGBA()
	if a < 32000 || a > 34000 {
		t.Fatal("WebP transparency not preserved")
	}
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO master.tenant(id,secret) VALUES('portal_http_two','synthetic-two');CREATE SCHEMA portal_http_two`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM master.tenant WHERE id='portal_http_two';DROP SCHEMA IF EXISTS portal_http_two CASCADE`)
	})
	if err := tenant.RunTenantMigrations(testenv.DatabaseURL(t), "portal_http_two"); err != nil {
		t.Fatal(err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"tenant_id": "portal_http_two", "role": "USER"}).SignedString([]byte("synthetic-two"))
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, token, schema string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "VC "+token)
		r.Header.Set("x-tenant-id", schema)
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		return w
	}
	if w := request("GET", "/media", f.token, "portal_http"); w.Code != 200 || !strings.Contains(w.Body.String(), saved.Data.ID.String()) {
		t.Fatal("owner selector missing uploaded Media")
	}
	if w := request("GET", "/media", token, "portal_http_two"); w.Code != 200 || strings.Contains(w.Body.String(), saved.Data.ID.String()) {
		t.Fatal("cross-tenant collection leaked")
	}
	if w := request("DELETE", "/media/"+saved.Data.ID.String(), token, "portal_http_two"); w.Code != 404 {
		t.Fatal("cross-tenant delete allowed")
	}
	if w := request("GET", "/media", f.token, "portal_http_two"); w.Code != 401 {
		t.Fatal("forged tenant selector accepted")
	}
}

func TestMediaDeletingStateCannotAcquireNewReferences(t *testing.T) {
	f := newMediaFixture(t)
	var input bytes.Buffer
	_ = png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	w := f.upload(input.Bytes(), "unused.png")
	if w.Code != 201 {
		t.Fatal("upload failed")
	}
	var saved struct{ Data media.Asset }
	if json.Unmarshal(w.Body.Bytes(), &saved) != nil {
		t.Fatal("invalid JSON")
	}
	f.tenantRequest("PUT", `{"slug":"media-shop","revision":0}`, 200)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.media_asset SET state='deleting' WHERE id=$1`, saved.Data.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.portal_config SET logo_media_id=$1`, saved.Data.ID); err == nil {
		t.Fatal("deleting image acquired a new logo reference")
	}
}

func TestMediaRecoveryRunsOnExistingWorker(t *testing.T) {
	f := newMediaFixture(t)
	redisURL := os.Getenv("TEST_REDIS_URL")
	if !strings.HasPrefix(redisURL, "redis://127.0.0.1:") || !strings.HasSuffix(redisURL, "/15") {
		t.Fatal("explicit isolated loopback Redis database15 required")
	}
	worker, err := scheduler.NewWorkerServer(redisURL, f.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	completed := make(chan error, 1)
	worker.SetMediaRecovery(func(ctx context.Context) error { err := f.handler.Recover(ctx); completed <- err; return err })
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.Shutdown)
	opt, err := asynq.ParseRedisURI(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	client := asynq.NewClient(opt)
	defer client.Close()
	if _, err := client.Enqueue(asynq.NewTask(scheduler.TypeMediaRecovery, nil), asynq.MaxRetry(0)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-completed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("existing worker did not run Media recovery")
	}
}

func TestMediaStorageFailuresKeepQuotaUntilFilesAreRemoved(t *testing.T) {
	f := newMediaFixture(t)
	var input bytes.Buffer
	if err := png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	request := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "VC "+f.token)
		r.Header.Set("x-tenant-id", "portal_http")
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		return w
	}
	quota := func(want int) {
		t.Helper()
		w := request("GET", "/media")
		var value struct{ Quota struct{ Used int } }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &value) != nil || value.Quota.Used != want {
			t.Fatalf("quota got%s want%d", w.Body.String(), want)
		}
	}
	// Deterministic filesystem failure even when tests run as root: replace tmp
	// directory with a file, without permission-bit assumptions or mocks.
	tempDir := filepath.Join(f.dir, "tmp")
	heldDir := filepath.Join(f.dir, "tmp-held")
	if err := os.Rename(tempDir, heldDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tempDir, []byte("synthetic blocker"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := f.upload(input.Bytes(), "fails.png"); w.Code != 503 {
		t.Fatal("write failure not reported")
	}
	if err := os.Remove(tempDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(heldDir, tempDir); err != nil {
		t.Fatal(err)
	}
	if err := f.handler.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	quota(0)
	w := f.upload(input.Bytes(), "delete-fails.png")
	if w.Code != 201 {
		t.Fatal("upload failed")
	}
	var saved struct{ Data media.Asset }
	if json.Unmarshal(w.Body.Bytes(), &saved) != nil {
		t.Fatal("invalid JSON")
	}
	final := filepath.Join(f.dir, "files", strings.TrimPrefix(saved.Data.URL, "/_portal-media/"))
	if err := os.Rename(final, final+".held"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(final, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(final, "blocker"), []byte("synthetic blocker"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := request("DELETE", "/media/"+saved.Data.ID.String()); w.Code != 503 {
		t.Fatal("unlink failure not reported")
	}
	quota(1)
	if err := os.Remove(filepath.Join(final, "blocker")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(final); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(final+".held", final); err != nil {
		t.Fatal(err)
	}
	if err := f.handler.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	quota(0)
}

func TestMediaQualitySamplesAndTwentyMegapixelBoundary(t *testing.T) {
	f := newMediaFixture(t)
	logo := image.NewNRGBA(image.Rect(0, 0, 240, 80))
	label := &font.Drawer{Dst: logo, Src: image.NewUniform(color.NRGBA{R: 40, G: 120, B: 230, A: 255}), Face: basicfont.Face7x13, Dot: fixed.P(12, 40)}
	label.DrawString("ATLAS synthetic logo")
	guide := image.NewNRGBA(image.Rect(0, 0, 800, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 800; x++ {
			guide.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	label = &font.Drawer{Dst: guide, Src: image.Black, Face: basicfont.Face7x13, Dot: fixed.P(20, 40)}
	label.DrawString("1. Open the application. 2. Sign in with the supplied account.")
	label.Dot = fixed.P(20, 80)
	label.DrawString("Synthetic guide - small text must remain legible, not blurred by JPEG.")
	photo := image.NewNRGBA(image.Rect(0, 0, 2000, 1200))
	for y := 0; y < 1200; y++ {
		for x := 0; x < 2000; x++ {
			photo.SetNRGBA(x, y, color.NRGBA{R: uint8((x * 255) / 2000), G: uint8((y * 255) / 1200), B: uint8((x+y)%180 + 60), A: 255})
		}
	}
	boundary := image.NewGray(image.Rect(0, 0, 5000, 4000))
	portrait := image.NewGray(image.Rect(0, 0, 4, 100000))
	for _, tc := range []struct {
		name          string
		img           image.Image
		jpeg          bool
		width, height int
	}{
		{"logo", logo, false, 240, 80}, {"guide-text", guide, false, 800, 200}, {"synthetic-photo", photo, true, 1600, 960}, {"twenty-megapixels", boundary, true, 1600, 1280}, {"narrow-portrait", portrait, false, 1, 1600},
	} {
		var input bytes.Buffer
		var err error
		ext := "png"
		if tc.jpeg {
			ext = "jpg"
			err = jpeg.Encode(&input, tc.img, &jpeg.Options{Quality: 95})
		} else {
			err = png.Encode(&input, tc.img)
		}
		if err != nil {
			t.Fatal(err)
		}
		w := f.upload(input.Bytes(), tc.name+"."+ext)
		if w.Code != 201 {
			t.Fatalf("%s sample rejected: %d %s", tc.name, w.Code, w.Body.String())
		}
		var saved struct{ Data media.Asset }
		if json.Unmarshal(w.Body.Bytes(), &saved) != nil {
			t.Fatal("invalid JSON")
		}
		served := httptest.NewRecorder()
		f.router.ServeHTTP(served, httptest.NewRequest("GET", saved.Data.URL, nil))
		img, _, err := image.Decode(bytes.NewReader(served.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds().Dx() != tc.width || img.Bounds().Dy() != tc.height {
			t.Fatalf("%s dimensions incorrect: %v", tc.name, img.Bounds())
		}
		if !tc.jpeg && tc.img.Bounds().Dx() == tc.width && tc.img.Bounds().Dy() == tc.height {
			for y := 0; y < tc.height; y++ {
				for x := 0; x < tc.width; x++ {
					if color.NRGBAModel.Convert(img.At(x, y)) != color.NRGBAModel.Convert(tc.img.At(x, y)) {
						t.Fatal("lossless text/logo pixels changed")
					}
				}
			}
		}
		t.Logf("sample %s source=%d bytes output=%d bytes output=%dx%d MIME=%s", tc.name, input.Len(), served.Body.Len(), tc.width, tc.height, saved.Data.MIME)
		if dir := os.Getenv("PORTAL_TEST_ARTIFACT_DIR"); dir != "" {
			if !strings.HasPrefix(dir, "/tmp/opencode/atlas-portal-cp02/") {
				t.Fatal("unsafe artifact directory")
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tc.name+"-input."+ext), input.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tc.name+"-output"+filepath.Ext(saved.Data.URL)), served.Body.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestMediaHundredActualUploadsThenParallelOverflow(t *testing.T) {
	f := newMediaFixture(t)
	var input bytes.Buffer
	if err := png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 99; i++ {
		if w := f.upload(input.Bytes(), "small.png"); w.Code != 201 {
			t.Fatalf("actual upload%d failed: %d %s", i+1, w.Code, w.Body.String())
		}
	}
	// Separate handlers model two API replicas: quota safety must come from the
	// shared DB lock, not a process-local decode semaphore.
	secondHandler, err := media.NewHandler(f.pool, f.dir)
	if err != nil {
		t.Fatal(err)
	}
	secondRouter := chi.NewRouter()
	secondHandler.RegisterRoutes(secondRouter, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	secondFixture := *f.portalFixture
	secondFixture.router = secondRouter
	second := &mediaFixture{portalFixture: &secondFixture, handler: secondHandler, dir: f.dir}
	start := make(chan struct{})
	statuses := make(chan int, 2)
	for _, fixture := range []*mediaFixture{f, second} {
		go func(f *mediaFixture) { <-start; statuses <- f.upload(input.Bytes(), "last.png").Code }(fixture)
	}
	close(start)
	counts := map[int]int{}
	for i := 0; i < 2; i++ {
		counts[<-statuses]++
	}
	if counts[201] != 1 || counts[409] != 1 {
		t.Fatalf("100th/101st overflow across handlers: %v", counts)
	}
}

func TestMediaPNGAndWebPExifOrientation(t *testing.T) {
	f := newMediaFixture(t)
	tiff := make([]byte, 26)
	copy(tiff, "II")
	binary.LittleEndian.PutUint16(tiff[2:], 42)
	binary.LittleEndian.PutUint32(tiff[4:], 8)
	binary.LittleEndian.PutUint16(tiff[8:], 1)
	binary.LittleEndian.PutUint16(tiff[10:], 0x112)
	binary.LittleEndian.PutUint16(tiff[12:], 3)
	binary.LittleEndian.PutUint32(tiff[14:], 1)
	binary.LittleEndian.PutUint16(tiff[18:], 6)
	var original bytes.Buffer
	if err := png.Encode(&original, image.NewNRGBA(image.Rect(0, 0, 8, 4))); err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 12+len(tiff))
	binary.BigEndian.PutUint32(chunk, uint32(len(tiff)))
	copy(chunk[4:], "eXIf")
	copy(chunk[8:], tiff)
	binary.BigEndian.PutUint32(chunk[8+len(tiff):], crc32.ChecksumIEEE(chunk[4:8+len(tiff)]))
	pngData := append(append(append([]byte(nil), original.Bytes()[:33]...), chunk...), original.Bytes()[33:]...)
	webp, _ := base64.StdEncoding.DecodeString("UklGRhwAAABXRUJQVlA4TA8AAAAvB8AAEAcQ/Y8CBiKi/wEA")
	// VP8X advertises alpha+EXIF; its canvas is8x4. EXIF carries raw TIFF.
	webpData := append([]byte(nil), webp[:12]...)
	webpData = append(webpData, []byte{'V', 'P', '8', 'X', 10, 0, 0, 0, 0x18, 0, 0, 0, 7, 0, 0, 3, 0, 0}...)
	webpData = append(webpData, webp[12:]...)
	webpData = append(webpData, []byte{'E', 'X', 'I', 'F', 26, 0, 0, 0}...)
	webpData = append(webpData, tiff...)
	binary.LittleEndian.PutUint32(webpData[4:], uint32(len(webpData)-8))
	for _, tc := range []struct {
		name string
		data []byte
	}{{"orientation.png", pngData}, {"orientation.webp", webpData}} {
		w := f.upload(tc.data, tc.name)
		if w.Code != 201 {
			t.Fatalf("%s failed: %d %s", tc.name, w.Code, w.Body.String())
		}
		var saved struct{ Data media.Asset }
		if json.Unmarshal(w.Body.Bytes(), &saved) != nil {
			t.Fatal("bad JSON")
		}
		if saved.Data.Width != 4 || saved.Data.Height != 8 {
			t.Fatalf("%s EXIF orientation was discarded instead of applied: %dx%d", tc.name, saved.Data.Width, saved.Data.Height)
		}
	}
}
