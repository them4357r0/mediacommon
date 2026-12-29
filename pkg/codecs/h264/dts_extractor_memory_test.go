package h264

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func heapAlloc() uint64 {
	var s runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&s)
	return s.HeapAlloc
}

func TestDTSExtractorMemory(t *testing.T) {
	sps := []byte{
		0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78,
		0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00,
		0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60,
		0xc6, 0x58,
	}
	idr := []byte{0x65, 0x88, 0x84, 0x00, 0x33, 0xff}

	before := heapAlloc()

	var extractors []*DTSExtractor
	for range 20 {
		// the parameter set is a slice of a large access unit
		au := make([]byte, 1024*1024)
		copy(au, sps)

		d := &DTSExtractor{}
		d.Initialize()
		_, err := d.Extract([][]byte{au[:len(sps)], idr}, 90000)
		require.NoError(t, err)

		// a parameter set above the limit is ignored
		large := make([]byte, maxParameterSetSize+1)
		copy(large, sps)
		_, err = d.Extract([][]byte{large, idr}, 93000)
		require.NoError(t, err)
		require.Equal(t, sps, d.sps)

		extractors = append(extractors, d)
	}

	require.Less(t, int64(heapAlloc())-int64(before), int64(1024*1024))
	runtime.KeepAlive(extractors)
}
