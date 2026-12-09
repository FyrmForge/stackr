package v1

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/labstack/echo/v5"
)

// echo v5's c.File resolves against the working directory; the installer
// sits next to the binary, which need not be under it.
func TestSendInstallerIgnoresWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "stackr-install")
	if err := os.WriteFile(p, []byte("bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	if err := sendInstaller(c, p); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || rec.Body.String() != "bytes" || rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("got %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
}
