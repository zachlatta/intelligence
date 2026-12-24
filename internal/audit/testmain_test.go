package audit_test

import (
	"os"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.RunWithTemplate(m)) }
