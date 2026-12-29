package h265

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDTSExtractorMemory(t *testing.T) {
	sample := casesDTSExtractor[0].sequence[0]
	sps, pps, idr := sample.au[1], sample.au[2], sample.au[3]

	heapAlloc := func() uint64 {
		var s runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&s)
		return s.HeapAlloc
	}

	// a slice of a large access unit
	inLargeUnit := func(nalu []byte) []byte {
		au := make([]byte, 1024*1024)
		return au[:copy(au, nalu)]
	}

	// a parameter set above the limit
	large := func(nalu []byte) []byte {
		ret := make([]byte, maxParameterSetSize+1)
		copy(ret, nalu)
		return ret
	}

	before := heapAlloc()

	var extractors []*DTSExtractor
	for range 20 {
		d := &DTSExtractor{}
		d.Initialize()
		_, err := d.Extract([][]byte{inLargeUnit(sps), inLargeUnit(pps), idr}, 90000)
		require.NoError(t, err)

		_, err = d.Extract([][]byte{large(sps), large(pps), idr}, 180000)
		require.NoError(t, err)
		require.Equal(t, sps, d.sps)
		require.Equal(t, pps, d.pps)

		extractors = append(extractors, d)
	}

	require.Less(t, int64(heapAlloc())-int64(before), int64(1024*1024))
	runtime.KeepAlive(extractors)
}
