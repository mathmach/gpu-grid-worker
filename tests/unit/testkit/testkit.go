package testkit

import (
	"testing"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
)

func HasCode(err error, code derr.Code) bool {
	appErr, ok := derr.AsAppError(err)
	return ok && appErr.Code == code
}

func MustNoErr(tb testing.TB, err error, desc string) {
	tb.Helper()
	if err != nil {
		tb.Fatalf("%s: %v", desc, err)
	}
}
