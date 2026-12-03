package portal_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func restorePortalContainerSnapshot(t *testing.T, ctx context.Context, docker func(...string) []byte, network, api, web, proxy, apiImage, restoredVolume, restoreDB, origin, mediaURL string, originalMedia []byte, client *http.Client, runAPI func(string, string)) string {
	t.Helper()
	project := strings.TrimSuffix(network, "_default")
	database := strings.TrimSpace(string(docker("ps", "-q", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service=database")))
	if database == "" || strings.ContainsAny(database, "\n ") {
		t.Fatal("single owned database container required")
	}
	if !strings.HasPrefix(restoreDB, "portal_restore_") {
		t.Fatal("invalid owned restore namespace")
	}
	// Register before creating anything: a failed restore must not leave its DB.
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", api).CombinedOutput()
		exec.Command("docker", "exec", database, "dropdb", "-U", "portal_test", "--if-exists", restoreDB).CombinedOutput()
	})
	// Quiesce the writer before taking the DB + filesystem snapshot together.
	docker("stop", "--time", "10", api)
	result, err := client.Get(origin + "/capacity-shop")
	if err != nil {
		t.Fatal(err)
	}
	result.Body.Close()
	if result.StatusCode != 503 {
		t.Fatalf("registry upstream outage got%d want503", result.StatusCode)
	}
	backup := t.TempDir()
	archive := "/tmp/" + restoreDB + ".dump"
	docker("exec", database, "pg_dump", "-U", "portal_test", "-d", "atlas_portal_test", "-Fc", "-f", archive)
	docker("cp", database+":"+archive, filepath.Join(backup, "database.dump"))
	docker("cp", api+":/app/data/portal-media", filepath.Join(backup, "media"))
	docker("exec", database, "createdb", "-U", "portal_test", restoreDB)
	docker("exec", database, "psql", "-U", "portal_test", "-d", restoreDB, "-v", "ON_ERROR_STOP=1", "-c", "CREATE EXTENSION IF NOT EXISTS timescaledb; SELECT timescaledb_pre_restore();")
	docker("exec", database, "pg_restore", "-U", "portal_test", "-d", restoreDB, "--exit-on-error", archive)
	docker("exec", database, "psql", "-U", "portal_test", "-d", restoreDB, "-v", "ON_ERROR_STOP=1", "-c", "SELECT timescaledb_post_restore();")
	docker("volume", "create", restoredVolume)
	docker("run", "--rm", "--mount", "type=volume,src="+restoredVolume+",dst=/restore", "--mount", "type=bind,src="+filepath.Join(backup, "media")+",dst=/backup,readonly", "--entrypoint", "/bin/sh", apiImage, "-c", "cp -a /backup/. /restore/")
	docker("rm", api)
	runAPI(restoreDB, restoredVolume)
	docker("restart", "--time", "5", web, proxy)
	if "https://"+strings.TrimSpace(string(docker("port", proxy, "8443/tcp"))) != origin {
		t.Fatal("restore changed browser origin")
	}
	timer := time.NewTimer(25 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
ready:
	for {
		select {
		case <-ctx.Done():
			t.Fatal("restore context ended")
		case <-timer.C:
			t.Fatal("restored stack not ready")
		case <-tick.C:
			response, err := client.Get(origin + mediaURL)
			if err == nil {
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				if response.StatusCode == 200 && bytes.Equal(body, originalMedia) {
					break ready
				}
			}
		}
	}
	output := strings.TrimSpace(string(docker("exec", database, "psql", "-U", "portal_test", "-d", restoreDB, "-At", "-v", "ON_ERROR_STOP=1", "-c", `SELECT (SELECT count(*) FROM portal_http.account_user)||':'||(SELECT count(*) FROM portal_http.portal_access)||':'||(SELECT count(*) FROM portal_http.media_asset WHERE state='ready')`)))
	if output != "1:1:1" {
		t.Fatalf("restored user/grant/Media counts mismatch: %s", output)
	}
	return database
}
