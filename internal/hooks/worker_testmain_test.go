package hooks

import (
	"os"
	"testing"

	"ccdp/internal/workerdispatch"
)

func TestMain(m *testing.M) {
	workerdispatch.RunIfWorker()
	os.Exit(m.Run())
}
