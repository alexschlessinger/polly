package main

import (
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/testutil"
)

func skipIfWindows(t *testing.T) { t.Helper(); testutil.SkipIfWindows(t) }
