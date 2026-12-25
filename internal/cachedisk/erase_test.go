package cachedisk

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEraseFreeRemovesDeletedFilesOnly(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "debugfs", "e2fsck"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}
	for _, opts := range []string{"-b 4096", "-b 1024", "-b 4096 -O ^64bit"} {
		t.Run(opts, func(t *testing.T) {
			dir := t.TempDir()
			src, img := filepath.Join(dir, "src"), filepath.Join(dir, "disk.img")
			os.Mkdir(src, 0o700)
			kept, secret := bytes.Repeat([]byte("this-stays "), 40_000), bytes.Repeat([]byte("this-goes "), 300_000)
			for i, name := range []string{"kept1", "secret1", "kept2", "secret2"} {
				if err := os.WriteFile(filepath.Join(src, name), [][]byte{kept, secret}[i%2], 0o600); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"-q", "-F", "-d", src}, strings.Fields(opts)...)
			run("mkfs.ext4", append(args, img, "300M")...)
			run("debugfs", "-w", "-R", "rm secret1", img)
			run("debugfs", "-w", "-R", "rm secret2", img)

			count := func(s string) int {
				b, err := os.ReadFile(img)
				if err != nil {
					t.Fatal(err)
				}
				return bytes.Count(b, []byte(s))
			}
			if count("this-goes") == 0 {
				t.Fatal("deleting alone removed the data; this test shows nothing")
			}
			before := count("this-stays")
			if err := eraseFree(img); err != nil {
				t.Fatal(err)
			}
			if n := count("this-goes"); n != 0 {
				t.Errorf("%d pieces of the deleted files are left", n)
			}
			if n := count("this-stays"); n != before {
				t.Errorf("kept files: %d pieces, had %d", n, before)
			}
			run("e2fsck", "-f", "-n", img)
			if got := run("debugfs", "-R", "cat kept2", img); !strings.Contains(got, string(kept)) {
				t.Error("kept2 changed")
			}
		})
	}
}

// Without holes the data is overwritten.
func TestEraseWritesZerosOverData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 3<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := writeZeros(f, 4096, 2<<20); err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat([]byte("x"), 3<<20)
	clear(want[4096 : 4096+2<<20])
	if got, _ := os.ReadFile(path); !bytes.Equal(got, want) {
		t.Error("wrong range overwritten")
	}
}
