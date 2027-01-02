package skills

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	MaxSkillPackageBytes    int64  = 30 * 1024 * 1024
	legacySkillPackageBytes int64  = 8 * 1024 * 1024
	zipFlagEncrypted        uint16 = 0x1
	zipFlagStrongEncrypted  uint16 = 0x40
)

type packageError struct {
	Status  int
	Message string
}

func (e packageError) Error() string {
	return e.Message
}

type skillPackage struct {
	Zip         []byte
	Directory   string
	Name        string
	Description string
	Size        int64
	SHA256      string
}

func readSkillPackage(w http.ResponseWriter, r *http.Request, maxBytes int64) (skillPackage, error) {
	allowRoot := !hasSkillsBeta(r) || isConsoleSkillRequest(r)
	if !allowRoot && maxBytes > legacySkillPackageBytes {
		maxBytes = legacySkillPackageBytes
	}
	pkg, err := readSkillPackageOptions(w, r, maxBytes, allowRoot)
	if err != nil || !isConsoleSkillRequest(r) {
		return pkg, err
	}
	if _, err := systemPackageDTO(pkg); err != nil {
		if errors.Is(err, errSkillPreviewTooLarge) {
			return skillPackage{}, packageError{Status: http.StatusRequestEntityTooLarge, Message: "SKILL.md exceeds 256 KiB preview limit"}
		}
		return skillPackage{}, err
	}
	return pkg, nil
}

func readSkillPackageOptions(w http.ResponseWriter, r *http.Request, maxBytes int64, allowRoot bool) (skillPackage, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+1024*1024)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return skillPackage{}, packageError{Status: http.StatusRequestEntityTooLarge, Message: "Skill package exceeds maximum size"}
		}
		return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Expected multipart form data with files[] fields"}
	}
	defer cleanupMultipart(r.MultipartForm)

	headers := collectSkillFileHeaders(r.MultipartForm)
	if len(headers) == 0 {
		return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Missing required multipart field: files[]"}
	}

	if len(headers) == 1 && isSkillArchiveFilename(originalFilename(headers[0])) {
		file, err := headers[0].Open()
		if err != nil {
			return skillPackage{}, err
		}
		data, err := readWithinBudget(file, maxBytes)
		closeErr := file.Close()
		if err != nil {
			return skillPackage{}, err
		}
		if closeErr != nil {
			return skillPackage{}, closeErr
		}
		return skillPackageFromArchive(data, maxBytes, allowRoot)
	}

	var files []normalizedSkillFile
	var total int64
	for _, header := range headers {
		normalized, top, err := validateArchivePath(originalFilename(header), allowRoot)
		if err != nil {
			return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: err.Error()}
		}
		file, err := header.Open()
		if err != nil {
			return skillPackage{}, err
		}
		data, err := readWithinBudget(file, maxBytes-total)
		closeErr := file.Close()
		if err != nil {
			return skillPackage{}, err
		}
		if closeErr != nil {
			return skillPackage{}, closeErr
		}
		total += int64(len(data))
		if total > maxBytes {
			return skillPackage{}, packageError{Status: http.StatusRequestEntityTooLarge, Message: "Skill package exceeds maximum size"}
		}
		_ = top
		files = append(files, normalizedSkillFile{Name: normalized, Data: data})
	}
	return skillPackageFromFiles(files, maxBytes, allowRoot)
}

type normalizedSkillFile struct {
	Name string
	Data []byte
}

func skillPackageFromArchive(data []byte, maxBytes int64, allowRoot bool) (skillPackage, error) {
	if len(data) == 0 {
		return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Skill package must contain files"}
	}
	if int64(len(data)) > maxBytes {
		return skillPackage{}, packageError{Status: http.StatusRequestEntityTooLarge, Message: "Skill package exceeds maximum size"}
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Skill package archive is not a valid zip file"}
	}

	if len(reader.File) > 4096 {
		return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Skill package contains too many entries"}
	}
	var files []normalizedSkillFile
	var total int64
	for _, file := range reader.File {
		name := strings.ReplaceAll(file.Name, "\\", "/")
		if shouldSkipArchiveEntry(name) || file.FileInfo().IsDir() {
			continue
		}
		if file.Mode()&os.ModeType != 0 {
			return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Skill package cannot contain symbolic links or special files"}
		}
		normalized, _, err := validateArchivePath(name, allowRoot)
		if err != nil {
			return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: err.Error()}
		}
		data, err := readArchiveEntry(file, maxBytes-total)
		if err != nil {
			return skillPackage{}, err
		}
		total += int64(len(data))
		if total > maxBytes {
			return skillPackage{}, packageError{Status: http.StatusRequestEntityTooLarge, Message: "Skill package exceeds maximum size"}
		}
		files = append(files, normalizedSkillFile{Name: normalized, Data: data})
	}
	return skillPackageFromFiles(files, maxBytes, allowRoot)
}

func readArchiveEntry(file *zip.File, remaining int64) ([]byte, error) {
	if file.Flags&(zipFlagEncrypted|zipFlagStrongEncrypted) != 0 {
		return nil, packageError{Status: http.StatusBadRequest, Message: "Encrypted skill package archives are not supported"}
	}
	if file.Method != zip.Store && file.Method != zip.Deflate {
		return nil, packageError{Status: http.StatusBadRequest, Message: "Skill package archive uses an unsupported compression method"}
	}
	data, err := readZipFile(file, remaining)
	if err == nil {
		return data, nil
	}
	var pkgErr packageError
	if errors.As(err, &pkgErr) {
		return nil, err
	}
	return nil, packageError{Status: http.StatusBadRequest, Message: "Skill package archive contains unreadable or corrupted entries"}
}

func skillPackageFromFiles(files []normalizedSkillFile, maxBytes int64, allowRoot bool) (skillPackage, error) {
	if allowRoot {
		var err error
		files, err = normalizeStableSkillFiles(files)
		if err != nil {
			return skillPackage{}, err
		}
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Name < files[j].Name
	})

	var zipBuf bytes.Buffer
	writer := zip.NewWriter(&zipBuf)
	var directory string
	var skillMD []byte
	var total int64
	seen := map[string]struct{}{}

	for _, file := range files {
		normalized, top, err := validateArchivePath(file.Name, false)
		if err != nil {
			writer.Close()
			return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: err.Error()}
		}
		if directory == "" {
			directory = top
		} else if directory != top {
			writer.Close()
			return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "All skill files must be under a single top-level directory"}
		}
		if _, ok := seen[normalized]; ok {
			writer.Close()
			return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Duplicate skill file path: " + normalized}
		}
		seen[normalized] = struct{}{}

		total += int64(len(file.Data))
		if total > maxBytes {
			writer.Close()
			return skillPackage{}, packageError{Status: http.StatusRequestEntityTooLarge, Message: "Skill package exceeds maximum size"}
		}
		if normalized == directory+"/SKILL.md" {
			skillMD = file.Data
		}

		entry, err := writer.CreateHeader(&zip.FileHeader{Name: normalized, Method: zip.Deflate})
		if err != nil {
			writer.Close()
			return skillPackage{}, err
		}
		if _, err := entry.Write(file.Data); err != nil {
			writer.Close()
			return skillPackage{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return skillPackage{}, err
	}
	if directory == "" {
		return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Skill package must contain files"}
	}
	if len(skillMD) == 0 {
		return skillPackage{}, packageError{Status: http.StatusBadRequest, Message: "Skill package must contain SKILL.md at the top level"}
	}
	if int64(zipBuf.Len()) > maxBytes {
		return skillPackage{}, packageError{Status: http.StatusRequestEntityTooLarge, Message: "Skill package exceeds maximum size"}
	}

	sum := sha256.Sum256(zipBuf.Bytes())
	meta := parseSkillMetadata(skillMD, directory)
	return skillPackage{
		Zip:         zipBuf.Bytes(),
		Directory:   directory,
		Name:        meta.Name,
		Description: meta.Description,
		Size:        int64(zipBuf.Len()),
		SHA256:      hex.EncodeToString(sum[:]),
	}, nil
}

func isSkillArchiveFilename(filename string) bool {
	name := strings.ToLower(strings.TrimSpace(filename))
	return strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".skill")
}

func shouldSkipArchiveEntry(name string) bool {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if name == "" {
		return true
	}
	parts := strings.Split(name, "/")
	if len(parts) == 0 {
		return true
	}
	if parts[0] == "__MACOSX" {
		return true
	}
	for _, part := range parts {
		if part == ".DS_Store" || strings.HasPrefix(part, "._") {
			return true
		}
	}
	return false
}

func readZipFile(file *zip.File, remaining int64) ([]byte, error) {
	rc, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return readWithinBudget(rc, remaining)
}

func readWithinBudget(reader io.Reader, remaining int64) ([]byte, error) {
	if remaining < 0 {
		remaining = 0
	}
	data, err := io.ReadAll(io.LimitReader(reader, remaining+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > remaining {
		return nil, packageError{Status: http.StatusRequestEntityTooLarge, Message: "Skill package exceeds maximum size"}
	}
	return data, nil
}

func collectSkillFileHeaders(form *multipart.Form) []*multipart.FileHeader {
	if form == nil || form.File == nil {
		return nil
	}
	var headers []*multipart.FileHeader
	headers = append(headers, form.File["files[]"]...)
	headers = append(headers, form.File["files"]...)
	return headers
}

func originalFilename(header *multipart.FileHeader) string {
	disposition := header.Header.Get("Content-Disposition")
	if disposition != "" {
		if _, params, err := mime.ParseMediaType(disposition); err == nil {
			if filename := params["filename"]; filename != "" {
				return filename
			}
		}
	}
	return header.Filename
}

func validateArchivePath(filename string, allowRoot bool) (string, string, error) {
	filename = strings.ReplaceAll(strings.TrimSpace(filename), "\\", "/")
	if filename == "" {
		filename = "anonymous_file"
	}
	if strings.HasPrefix(filename, "/") || strings.Contains(filename, "\x00") {
		return "", "", fmt.Errorf("Invalid skill file path: %s", filename)
	}
	for _, part := range strings.Split(filename, "/") {
		if part == ".." {
			return "", "", fmt.Errorf("Invalid skill file path: %s", filename)
		}
	}
	cleaned := path.Clean(filename)
	if cleaned == "." || cleaned == "/" || strings.HasPrefix(cleaned, "../") || cleaned == ".." || path.IsAbs(cleaned) {
		return "", "", fmt.Errorf("Invalid skill file path: %s", filename)
	}
	parts := strings.Split(cleaned, "/")
	if (!allowRoot && len(parts) < 2) || parts[0] == "" || parts[0] == "." || parts[0] == ".." {
		return "", "", fmt.Errorf("Skill files must be under a top-level directory")
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", "", fmt.Errorf("Invalid skill file path: %s", filename)
		}
	}
	return cleaned, parts[0], nil
}

func cleanupMultipart(form *multipart.Form) {
	if form != nil {
		_ = form.RemoveAll()
	}
}

var skillSlugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func normalizeStableSkillFiles(files []normalizedSkillFile) ([]normalizedSkillFile, error) {
	var rootName string
	for _, file := range files {
		if file.Name == "SKILL.md" {
			rootName = parseSkillMetadata(file.Data, "").Name
			break
		}
	}
	if rootName != "" {
		if !validSkillSlug(rootName) {
			return nil, packageError{Status: http.StatusBadRequest, Message: "Skill name must be a kebab-case slug of at most 64 characters"}
		}
		normalized := make([]normalizedSkillFile, len(files))
		for i, file := range files {
			normalized[i] = normalizedSkillFile{Name: rootName + "/" + file.Name, Data: file.Data}
		}
		return normalized, nil
	}
	for _, file := range files {
		if strings.HasSuffix(file.Name, "/SKILL.md") && strings.Count(file.Name, "/") == 1 {
			directory := strings.TrimSuffix(file.Name, "/SKILL.md")
			name := parseSkillMetadata(file.Data, directory).Name
			if !validSkillSlug(name) || name != directory {
				return nil, packageError{Status: http.StatusBadRequest, Message: "Skill directory must match its kebab-case name"}
			}
			return files, nil
		}
	}
	return nil, packageError{Status: http.StatusBadRequest, Message: "Skill package must contain SKILL.md at the root or in one enclosing directory"}
}

func validSkillSlug(name string) bool {
	return len(name) <= 64 && skillSlugPattern.MatchString(name) && !strings.Contains(name, "anthropic") && !strings.Contains(name, "claude")
}
