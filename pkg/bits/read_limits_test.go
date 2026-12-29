package bits //nolint:revive

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadBitsLimits(t *testing.T) {
	buf := []byte{0xff}

	pos := 8
	v, err := ReadBits(buf, &pos, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(0), v)
	require.Equal(t, 8, pos)

	pos = 0
	for _, n := range []int{-1, 65} {
		_, err = ReadBits(make([]byte, 16), &pos, n)
		require.Error(t, err)
	}
	require.Equal(t, uint64(0), ReadBitsUnsafe(buf, &pos, -1))
}
