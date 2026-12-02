//go:build !linux

package receiptadoption

import "os"

// The adoption journal is unavailable without Linux ownership checks.
func secureJournalOwner(os.FileInfo, bool) bool { return false }
