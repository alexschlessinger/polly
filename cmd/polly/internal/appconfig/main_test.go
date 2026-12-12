package appconfig

import (
	"os"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/testutil"
)

var testMainHome string

func TestMain(m *testing.M) {
	os.Exit(testutil.RunTestMain(m, &testMainHome))
}
