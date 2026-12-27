package bridge

import (
	"fmt"
	"os"
	"testing"

	"github.com/orchael/bridgectl/internal/testisolation"
)

func TestMain(m *testing.M) {
	if err := testisolation.Require(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}
