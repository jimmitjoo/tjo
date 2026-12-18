package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRandomStringCryptographicallySecure(t *testing.T) {
	generated := make(map[string]bool)
	const iterations = 100
	const length = 32

	for i := 0; i < iterations; i++ {
		str := RandomString(length)
		if len(str) != length {
			t.Errorf("Expected length %d, got %d", length, len(str))
		}
		if generated[str] {
			t.Errorf("Duplicate string generated: %s", str)
		}
		generated[str] = true

		for _, char := range str {
			if !strings.ContainsRune(randomStringSource, char) {
				t.Errorf("Invalid character in random string: %c", char)
			}
		}
	}
}

func TestCreateDirIfNotExists(t *testing.T) {
	testDir := filepath.Join(t.TempDir(), "newdir")

	if err := CreateDirIfNotExists(testDir); err != nil {
		t.Fatalf("CreateDirIfNotExists failed: %v", err)
	}
	info, err := os.Stat(testDir)
	if err != nil {
		t.Fatalf("expected directory to exist: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("expected %s to be a directory", testDir)
	}
	if err := CreateDirIfNotExists(testDir); err != nil {
		t.Errorf("CreateDirIfNotExists on existing dir failed: %v", err)
	}
}

func TestCreateFileIfNotExists(t *testing.T) {
	testFile := filepath.Join(t.TempDir(), "test.txt")

	if err := CreateFileIfNotExists(testFile); err != nil {
		t.Fatalf("CreateFileIfNotExists failed: %v", err)
	}
	if !FileExists(testFile) {
		t.Fatal("expected file to exist")
	}
	if err := CreateFileIfNotExists(testFile); err != nil {
		t.Errorf("CreateFileIfNotExists on existing file failed: %v", err)
	}
}
