//go:build !tinyasr

package ai

import (
	"errors"

	"gocalis/internal/config"
)

func newTinyASRDecoder(config.ASRConfig, int) (offlineDecoder, error) {
	return nil, errors.New("this gocalis was built without tinyasr: run scripts/build_tinyasr.sh and build with -tags tinyasr (Docker: TINYASR=1)")
}
