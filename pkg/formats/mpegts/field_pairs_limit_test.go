package mpegts

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
)

func TestFieldPairerHeldSizeLimit(t *testing.T) {
	// a first field of a MPEG-2 picture, followed by padding
	first := make([]byte, h264.MaxAccessUnitSize)
	copy(first, []byte{0, 0, 1, 0, 0, 0, 0, 0, 0, 1, 0xb5, 0x8f, 0xff, 0xf1})

	delivered := 0
	r := &Reader{
		pairers: make(map[uint16]*fieldPairer),
		onData:  make(map[uint16]func(int64, int64, []byte) error),
	}

	for pid := range uint16(10) {
		r.pairers[pid] = &fieldPairer{mpeg2: true}
		r.onData[pid] = func(int64, int64, []byte) error {
			delivered++
			return nil
		}
		require.NoError(t, r.videoPES(r.pairers[pid], pid, &videoUnit{data: append([]byte(nil), first...)}))
	}

	require.Equal(t, maxHeldFieldsSize, r.heldSize())
	require.Equal(t, 8, delivered)
}

func TestFieldPairerSPSLimit(t *testing.T) {
	p := &fieldPairer{sps: &h264.SPS{}}
	p.parseSPS(make([]byte, maxCachedSPSSize+1))
	require.Nil(t, p.sps)
	require.Zero(t, cap(p.rawSPS))
}
