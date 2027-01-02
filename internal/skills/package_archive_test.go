package skills

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
)

func buildTestSkillZip(t *testing.T, method uint16, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	entry, err := writer.CreateHeader(&zip.FileHeader{
		Name:   "demo/SKILL.md",
		Method: method,
	})
	if err != nil {
		t.Fatalf("create zip entry: %v", err)
	}
	if _, err := entry.Write([]byte(content)); err != nil {
		t.Fatalf("write zip entry: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	return buf.Bytes()
}

func patchZipFlagsAndMethod(t *testing.T, raw []byte, flags uint16, method uint16) []byte {
	t.Helper()
	patched := bytes.Clone(raw)
	lfhSig := []byte{0x50, 0x4b, 0x03, 0x04}
	cdfhSig := []byte{0x50, 0x4b, 0x01, 0x02}
	lfhIdx := bytes.Index(patched, lfhSig)
	cdfhIdx := bytes.Index(patched, cdfhSig)
	if lfhIdx < 0 || cdfhIdx < 0 {
		t.Fatal("missing zip headers")
	}
	binary.LittleEndian.PutUint16(patched[lfhIdx+6:lfhIdx+8], flags)
	binary.LittleEndian.PutUint16(patched[lfhIdx+8:lfhIdx+10], method)
	binary.LittleEndian.PutUint16(patched[cdfhIdx+8:cdfhIdx+10], flags)
	binary.LittleEndian.PutUint16(patched[cdfhIdx+10:cdfhIdx+12], method)
	return patched
}

func patchZipCRC32(t *testing.T, raw []byte) []byte {
	t.Helper()
	patched := bytes.Clone(raw)
	lfhSig := []byte{0x50, 0x4b, 0x03, 0x04}
	cdfhSig := []byte{0x50, 0x4b, 0x01, 0x02}
	lfhIdx := bytes.Index(patched, lfhSig)
	cdfhIdx := bytes.Index(patched, cdfhSig)
	if lfhIdx < 0 || cdfhIdx < 0 {
		t.Fatal("missing zip headers")
	}
	patched[lfhIdx+14] ^= 0xff
	patched[cdfhIdx+16] ^= 0xff
	return patched
}

func TestSkillPackageFromArchiveRejectsEncryptedUnsupportedAndCorruptedZipsAs400(t *testing.T) {
	validSkillMD := "---\nname: demo\ndescription: Test skill\n---\n# Demo\n"
	baseStore := buildTestSkillZip(t, zip.Store, validSkillMD)
	baseDeflate := buildTestSkillZip(t, zip.Deflate, validSkillMD)

	for _, valid := range [][]byte{baseStore, baseDeflate} {
		if _, err := skillPackageFromArchive(valid, MaxSkillPackageBytes, true); err != nil {
			t.Fatalf("valid archive rejected: %v", err)
		}
	}

	cases := []struct {
		name string
		data []byte
	}{
		{name: "encrypted flag 0x1", data: patchZipFlagsAndMethod(t, baseStore, 0x1, zip.Store)},
		{name: "strong encrypted flag 0x40", data: patchZipFlagsAndMethod(t, baseStore, 0x40, zip.Store)},
		{name: "unsupported method 99", data: patchZipFlagsAndMethod(t, baseStore, 0x0, 99)},
		{name: "unsupported method bzip2 12", data: patchZipFlagsAndMethod(t, baseStore, 0x0, 12)},
		{name: "corrupted crc32", data: patchZipCRC32(t, baseDeflate)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := skillPackageFromArchive(tc.data, MaxSkillPackageBytes, true)
			pkgErr, ok := errors.AsType[packageError](err)
			if !ok || pkgErr.Status != http.StatusBadRequest {
				t.Fatalf("skillPackageFromArchive() error = %v, want 400 packageError", err)
			}
			appErr, ok := errors.AsType[*apperr.Error](mapSkillPackageError(err))
			if !ok || appErr.Kind != apperr.InvalidArgument {
				t.Fatalf("mapSkillPackageError() = %v, want InvalidArgument", appErr)
			}
		})
	}
}

func TestSkillPackageFromArchivePreserves413AndReadZipFileRawErrors(t *testing.T) {
	largeSkillMD := "---\nname: demo\ndescription: Test skill\n---\n" + strings.Repeat("a", 4096)
	largeZip := buildTestSkillZip(t, zip.Deflate, largeSkillMD)
	_, err := skillPackageFromArchive(largeZip, 512, true)
	pkgErr, ok := errors.AsType[packageError](err)
	if !ok || pkgErr.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized archive error = %v, want 413 packageError", err)
	}

	corrupted := patchZipCRC32(t, buildTestSkillZip(t, zip.Deflate, "---\nname: demo\ndescription: Test\n---\n"))
	reader, err := zip.NewReader(bytes.NewReader(corrupted), int64(len(corrupted)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	_, readErr := readZipFile(reader.File[0], MaxSkillPackageBytes)
	if readErr == nil {
		t.Fatal("readZipFile accepted corrupted entry")
	}
	if _, isPkgErr := errors.AsType[packageError](readErr); isPkgErr {
		t.Fatalf("readZipFile unexpectedly wrapped raw zip error as packageError: %v", readErr)
	}
}
