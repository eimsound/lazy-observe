package account_test

import (
	"os"
	"testing"

	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestMain(m *testing.M) {
	meta.EnableFastPasswordsForTest()
	os.Exit(m.Run())
}
