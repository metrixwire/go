package metrixwire_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metrixwire "github.com/metrixwire/go"
)

func explode() { panic(errors.New("kaboom")) }

func TestServePanicIsRecordedAndRepanicked(t *testing.T) {
	collect := metrixwire.EnableForTest(t)
	h := metrixwire.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { explode() }))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic must reach net/http")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/p", nil))
	}()
	got := collect()
	if len(got) != 1 || got[0]["status"] != "error" {
		t.Fatalf("want one error trace, got %v", got)
	}
	exc := got[0]["meta"].(map[string]any)["exception"].(map[string]any)
	stack := exc["stack"].(string)
	lines := strings.Split(stack, "\n")
	if exc["message"] != "kaboom" || exc["type"] != "panic" || len(lines) < 2 || !strings.Contains(lines[1], "go_test.explode") {
		t.Errorf("the stack must start at the panic site:\n%s", stack)
	}
	if strings.Contains(stack, "created by") || strings.Contains(stack, ".Wrap.") {
		t.Errorf("goroutine creation lines are not frames:\n%s", stack)
	}
}
