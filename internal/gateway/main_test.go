package gateway

import (
	"os"
	"testing"

	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestMain(m *testing.M) {
	// The external server must see production-strength credentials on disk.
	if os.Getenv("LO_E2E_BINARY") == "" {
		meta.EnableFastPasswordsForTest()
	}
	os.Exit(m.Run())
}
