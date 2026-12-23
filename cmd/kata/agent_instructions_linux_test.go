package main

import (
	"io/fs"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestOverwriteInstructionFileSeals(t *testing.T) {
	for _, tc := range []struct {
		name string
		seal int
	}{{"truncate", unix.F_SEAL_SHRINK}, {"write", unix.F_SEAL_GROW}} {
		t.Run(tc.name, func(t *testing.T) {
			fd, err := unix.MemfdCreate("instructions", unix.MFD_ALLOW_SEALING|unix.MFD_CLOEXEC)
			require.NoError(t, err)
			file := os.NewFile(uintptr(fd), "instructions")
			t.Cleanup(func() { _ = file.Close() })
			_, err = file.WriteAt([]byte("old"), 0)
			require.NoError(t, err)
			_, err = unix.FcntlInt(file.Fd(), unix.F_ADD_SEALS, tc.seal)
			require.NoError(t, err)
			dup, err := unix.Dup(fd)
			require.NoError(t, err)
			err = overwriteInstructionFile(os.NewFile(uintptr(dup), "instructions"), []byte("new"))
			require.ErrorIs(t, err, fs.ErrPermission)
			if tc.seal == unix.F_SEAL_GROW {
				require.ErrorIs(t, err, errWrittenInPlace)
				return
			}
			require.NotErrorIs(t, err, errWrittenInPlace)
			data := make([]byte, 3)
			_, err = file.ReadAt(data, 0)
			require.NoError(t, err)
			require.Equal(t, "old", string(data))
		})
	}
}
