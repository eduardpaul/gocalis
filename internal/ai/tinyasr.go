//go:build tinyasr

package ai

// The library is not in the repository: scripts/build_tinyasr.sh builds it
// from its pinned source into third_party/tinyasr.

/*
#cgo CFLAGS: -I${SRCDIR}/../../third_party/tinyasr
#cgo LDFLAGS: ${SRCDIR}/../../third_party/tinyasr/libtinyasr.a -lm -ldl -lpthread
#include <stdlib.h>
#include "tinyasr.h"
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"strings"
	"unsafe"

	"gocalis/internal/config"
)

const tinyASRErrLen = 512

// tinyASRDecoder runs tinyasr (github.com/dkaraush/tinyasr) in its whole-file
// mode, the more accurate of its two: gocalis transcribes finished utterances.
type tinyASRDecoder struct {
	models   *C.tinyasr_models
	lang     *C.char
	hotwords *C.char // nil: none
	score    C.float
}

func newTinyASRDecoder(cfg config.ASRConfig, numThreads int) (offlineDecoder, error) {
	errBuf := (*C.char)(C.calloc(1, tinyASRErrLen))
	defer C.free(unsafe.Pointer(errBuf))
	model, vad := C.CString(cfg.Model), C.CString(cfg.VADModel)
	defer C.free(unsafe.Pointer(model))
	defer C.free(unsafe.Pointer(vad))

	models := C.tinyasr_load_file(model, vad, errBuf, tinyASRErrLen)
	if models == nil {
		return nil, fmt.Errorf("failed to load tinyasr: %s", C.GoString(errBuf))
	}
	C.tinyasr_set_threads(models, C.uint32_t(max(numThreads, 1)))
	d := &tinyASRDecoder{models: models, lang: C.CString(cfg.Language), score: C.float(cfg.HotwordsScore)}
	if len(cfg.Hotwords) > 0 {
		// The library takes a text and picks the words out of it, pairs of
		// neighbours included. A lone "." keeps it from pairing the last word
		// of one entry with the first of the next.
		d.hotwords = C.CString(strings.Join(cfg.Hotwords, " . "))
	}
	// A language the pack does not have is only refused when a recognition
	// starts: find out now, not at the first command.
	file, err := d.start()
	if err != nil {
		d.close()
		return nil, err
	}
	C.tinyasr_file_free(file)
	return d, nil
}

func (d *tinyASRDecoder) start() (*C.tinyasr_file, error) {
	errBuf := (*C.char)(C.calloc(1, tinyASRErrLen))
	defer C.free(unsafe.Pointer(errBuf))
	file := C.tinyasr_file_new(d.models, d.lang, 0, errBuf, tinyASRErrLen)
	if file == nil {
		return nil, fmt.Errorf("tinyasr: %s", C.GoString(errBuf))
	}
	return file, nil
}

func (d *tinyASRDecoder) decode(samples []float32) (string, error) {
	if len(samples) == 0 {
		return "", nil
	}
	file, err := d.start()
	if err != nil {
		return "", err
	}
	defer C.tinyasr_file_free(file)
	if d.hotwords != nil {
		C.tinyasr_file_set_context(file, d.hotwords, nil, nil, d.score)
	}
	C.tinyasr_file_push(file, (*C.float)(unsafe.Pointer(&samples[0])), C.size_t(len(samples)))
	C.tinyasr_file_finish(file)

	var text strings.Builder
	for {
		piece := C.tinyasr_file_next(file) // owned by file, valid until the next call
		if piece == nil {
			return text.String(), nil
		}
		var words []struct {
			Text string `json:"text"`
			Join bool   `json:"join"` // written without a space before it
		}
		if err := json.Unmarshal([]byte(C.GoString(piece)), &words); err != nil {
			return "", fmt.Errorf("tinyasr result: %w", err)
		}
		for _, w := range words {
			if !w.Join && text.Len() > 0 {
				text.WriteByte(' ')
			}
			text.WriteString(w.Text)
		}
	}
}

func (d *tinyASRDecoder) close() {
	C.tinyasr_free(d.models)
	C.free(unsafe.Pointer(d.lang))
	C.free(unsafe.Pointer(d.hotwords))
}
