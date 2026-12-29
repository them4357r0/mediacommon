package h264

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnnexBUnmarshalTinyNALUsAllocation(t *testing.T) {
	const count = 1024 * 1024
	buf := bytes.Repeat([]byte{0, 0, 1, 1}, count)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var au AnnexB
	err := au.Unmarshal(buf)
	runtime.ReadMemStats(&after)

	require.EqualError(t, err, "NALU count (1048576) exceeds maximum allowed (50)")
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64*1024))
}
