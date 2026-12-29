package mpegts

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

func TestReaderMPEG1VideoShortFrame(t *testing.T) {
	valid := [][]byte{
		{0, 0, 1, 0xb3},
		append([]byte{0, 0, 1, 0, 0, 0x0f, 0, 0, 1, 1}, bytes.Repeat([]byte{0x55}, 3000)...),
	}
	invalid := [][]byte{
		{1},
		{0, 0, 1},
		{0, 0, 1, 0xb3, 0, 0, 1},
	}

	var buf bytes.Buffer
	track := &Track{PID: 256, Codec: &codecs.MPEG1Video{}}
	w := &Writer{W: &buf, Tracks: []*Track{track}}
	require.NoError(t, w.Initialize())

	for i, frame := range append(append([][]byte{valid[1]}, invalid...), valid...) {
		require.NoError(t, w.WriteMPEG1Video(track, int64(i)*3600, frame))
	}

	for _, withDTS := range []bool{false, true} {
		r := &Reader{R: bytes.NewReader(buf.Bytes())}
		require.NoError(t, r.Initialize())

		var frames [][]byte
		errs := 0
		r.OnDecodeError(func(error) { errs++ })

		if withDTS {
			r.OnDataMPEG1Video2(r.Tracks()[0], func(_ int64, _ int64, frame []byte) error {
				frames = append(frames, frame)
				return nil
			})
		} else {
			r.OnDataMPEG1Video(r.Tracks()[0], func(_ int64, frame []byte) error {
				frames = append(frames, frame)
				return nil
			})
		}

		var err error
		for err == nil {
			err = r.Read()
		}
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, [][]byte{valid[1], valid[0], valid[1]}, frames)
		require.Equal(t, len(invalid), errs)
	}
}
