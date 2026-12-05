package canvas

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

// A request that applies a limits change, a move or a remove outlives the
// panel's request timeout and the client's cancel: the drawer is drawn on
// what is left.
func TestDetachDropsTheRequestDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	req := httptest.NewRequest("POST", "/", nil).WithContext(ctx)
	c := echo.New().NewContext(req, httptest.NewRecorder())
	detach(c)
	cancel()
	if _, ok := c.Request().Context().Deadline(); ok || c.Request().Context().Err() != nil {
		t.Fatal("the request still ends with the timeout or the client")
	}
}
