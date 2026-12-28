package tooleval

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"strconv"
	"strings"
)

func Rewards(dir string) (map[string]float64, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := root.ReadFile("reward.json")
	if errors.Is(err, fs.ErrNotExist) {
		text, err := root.ReadFile("reward.txt")
		if err != nil {
			return nil, err
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(string(text)), 64)
		if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
			return nil, errors.New("invalid Harbor reward")
		}
		return map[string]float64{"reward": value}, nil
	}
	if err != nil {
		return nil, err
	}
	var values map[string]*float64
	if json.Unmarshal(data, &values) != nil || len(values) == 0 {
		return nil, errors.New("invalid Harbor rewards")
	}
	rewards := make(map[string]float64, len(values))
	for k, v := range values {
		if v == nil || k == "" {
			return nil, errors.New("missing Harbor reward")
		}
		rewards[k] = *v
	}
	return rewards, nil
}

type Tree map[string][32]byte

func Snapshot(dir string) (Tree, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	tree := Tree{}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("workspace contains non-regular entry")
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		if _, err = io.Copy(h, f); err != nil {
			return err
		}
		tree[name] = [32]byte(h.Sum(nil))
		return nil
	})
	return tree, err
}

func Verify(before, after Tree, expected map[string]string) bool {
	for name, content := range expected {
		hash, ok := after[name]
		if !ok || hash != sha256.Sum256([]byte(content)) {
			return false
		}
	}
	for name, hash := range after {
		if _, ok := expected[name]; ok {
			continue
		}
		if original, ok := before[name]; !ok || original != hash {
			return false
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			return false
		}
	}
	return true
}

func InitialTree() Tree {
	tree := Tree{}
	for name, content := range Fixture() {
		tree[name] = sha256.Sum256([]byte(content))
	}
	return tree
}
