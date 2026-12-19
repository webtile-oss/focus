package selfupdate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/webtile-oss/focus/internal/brand"
)

// EnvVar is the environment variable that overrides the setting file: "on" or "off".
const EnvVar = "WEBTILE_FOCUS_UPDATE_CHECK"

// Source names where the effective on/off value of an UpdateCheckSetting comes from, when the
// environment variable does not decide it.
const (
	// SourceFile means the persisted setting file decides.
	SourceFile = "setting file"
	// SourceDefault means neither the environment nor the setting file is set, so the check is on.
	SourceDefault = "default"
)

const (
	// settingFileName is the setting file under the user config directory.
	settingFileName = "update-check.json"
	// cacheFileName is the cache file under the user cache directory.
	cacheFileName = "release-check.json"
	// settingMode is the permission of the setting and cache files.
	settingMode fs.FileMode = 0o600
)

// UpdateCheckPaths holds the setting and cache file paths of the daily release check.
type UpdateCheckPaths struct {
	// Setting is the file holding the persisted on/off preference.
	Setting string
	// Cache is the file holding the last release check result.
	Cache string
}

// UpdateCheckSetting is the resolved effective state of the daily release check.
type UpdateCheckSetting struct {
	// On reports whether the daily check is enabled.
	On bool
	// Source is EnvVar when the environment decides, SourceFile when the setting file does, and
	// SourceDefault otherwise.
	Source string
}

// DescribeSource returns a human-readable phrase describing where s was configured.
func (s UpdateCheckSetting) DescribeSource() string {
	switch s.Source {
	case EnvVar:
		return "set by " + EnvVar
	case SourceFile:
		return "set in the setting file"
	default:
		return "not set (default)"
	}
}

// SettingPathIn returns the update-check setting path under configDir (<configDir>/webtile/focus/update-check.json).
func SettingPathIn(configDir string) string {
	if configDir == "" {
		return ""
	}
	return brand.DirPath(configDir, settingFileName)
}

// CachePathIn returns the release-check cache path under cacheDir (<cacheDir>/webtile/focus/release-check.json).
func CachePathIn(cacheDir string) string {
	if cacheDir == "" {
		return ""
	}
	return brand.DirPath(cacheDir, cacheFileName)
}

// SettingPath returns the setting file under the user config directory (<configDir>/webtile/focus/update-check.json).
func SettingPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate the user config directory: %w", err)
	}
	return SettingPathIn(configDir), nil
}

// CachePath returns the cache file under the user cache directory (<cacheDir>/webtile/focus/release-check.json).
func CachePath() (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate the user cache directory: %w", err)
	}
	return CachePathIn(cacheDir), nil
}

// DefaultPaths returns the setting file under the user config directory and the cache file under
// the user cache directory, both under webtile/focus.
func DefaultPaths() (UpdateCheckPaths, error) {
	setting, err := SettingPath()
	if err != nil {
		return UpdateCheckPaths{}, err
	}
	cache, err := CachePath()
	if err != nil {
		return UpdateCheckPaths{}, err
	}
	return UpdateCheckPaths{
		Setting: setting,
		Cache:   cache,
	}, nil
}

// Resolve returns the effective update-check setting. A non-empty envValue decides ("on" or "off").
// Otherwise the setting file at settingPath decides, and a missing file defaults to off. Any other
// envValue or an unreadable setting file returns an error with On false.
func Resolve(envValue, settingPath string) (UpdateCheckSetting, error) {
	switch envValue {
	case "":
	case "on", "off":
		return UpdateCheckSetting{On: envValue == "on", Source: EnvVar}, nil
	default:
		return UpdateCheckSetting{Source: SourceDefault}, fmt.Errorf("%s must be on or off, got %q", EnvVar, envValue)
	}
	on, found, err := ReadSetting(settingPath)
	if err != nil {
		return UpdateCheckSetting{Source: SourceDefault}, err
	}
	if !found {
		return UpdateCheckSetting{On: true, Source: SourceDefault}, nil
	}
	return UpdateCheckSetting{On: on, Source: SourceFile}, nil
}

// settingDocument is the JSON document of the setting file. Enabled is a pointer so ReadSetting
// rejects a document that omits "enabled" or sets it to null instead of treating it as false.
type settingDocument struct {
	Enabled *bool `json:"enabled"`
	// Version 2 marks a setting written by 0.1.5 or later. Installers before 0.1.5 wrote {"enabled": false} for every
	// user; that legacy "off" is ignored once (the default, on, applies) so those users see update notices. A user who
	// turns the check off again writes version 2, which is honored.
	Version int `json:"version,omitempty"`
}

// settingVersion is the Version written by WriteSetting.
const settingVersion = 2

// ReadSetting returns the persisted setting at path. found is false when there is no file, and
// then on is false. An empty path is treated as no file.
func ReadSetting(path string) (on, found bool, err error) {
	if path == "" {
		return false, false, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the user config setting file or a caller-chosen test path.
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("read update check setting: %w", err)
	}
	var doc settingDocument
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return false, false, fmt.Errorf("read update check setting %s: %w", path, err)
	}
	if doc.Enabled == nil {
		return false, false, fmt.Errorf("read update check setting %s: missing enabled field", path)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return false, false, fmt.Errorf("read update check setting %s: unexpected trailing data", path)
	}
	if !*doc.Enabled && doc.Version < settingVersion {
		return false, false, nil // legacy installer-written "off": ignored once, see settingDocument.Version
	}
	return *doc.Enabled, true, nil
}

// Write writes the update-check setting at path with mode 0600. The file is replaced atomically,
// and parent directories are created with mode 0700 when missing.
func Write(path string, on bool) error {
	if path == "" {
		return errors.New("write update check setting: empty path")
	}
	data, err := json.Marshal(settingDocument{Enabled: &on, Version: settingVersion})
	if err != nil {
		return fmt.Errorf("encode update check setting: %w", err)
	}
	if err := writeFileAtomic(path, append(data, '\n'), settingMode); err != nil {
		return fmt.Errorf("write update check setting %s: %w", path, err)
	}
	return nil
}

// Remove deletes the update-check setting file at path. removed is false when no file existed.
func Remove(path string) (removed bool, err error) {
	if path == "" {
		return false, nil
	}
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("remove update check setting %s: %w", path, err)
	}
	return true, nil
}

// writeFileAtomic replaces path with data through a temporary file in the same directory so a
// failed write leaves the old file intact and concurrent readers see either old or new content.
func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	err = writeAndClose(tmp, data, perm)
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}

// writeAndClose writes data to f, sets perm, and closes f. It returns the first error.
func writeAndClose(f *os.File, data []byte, perm fs.FileMode) error {
	_, err := f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
