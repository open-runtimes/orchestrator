package artifact

import (
	"errors"
	"fmt"
	"net/url"
	"orchestrator/internal/config"
	"path/filepath"
	"slices"
	"strings"
)

func validateURL(rawURL string) error {
	if rawURL == "" {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("malformed URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" && scheme != s3Scheme {
		return fmt.Errorf("URL scheme must be http, https, or s3, got %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return errors.New("URL must have a host")
	}
	if scheme == s3Scheme && strings.TrimPrefix(parsed.Path, "/") == "" {
		return errors.New("s3 URL must have a key: s3://bucket/key")
	}
	// s3://profile@bucket/key names a configured credential profile; the
	// credentials themselves never ride the URL.
	if scheme == s3Scheme && parsed.User != nil {
		if _, hasPassword := parsed.User.Password(); hasPassword {
			return errors.New("s3 URL must not carry credentials; name a profile as s3://profile@bucket/key")
		}
		if !config.ValidS3ProfileName(parsed.User.Username()) {
			return errors.New("s3 profile must be lower case letters, digits and underscores, starting with a letter")
		}
	}
	return nil
}

// ValidatePersistURL admits the object a persistent sandbox saves to and
// restores from: s3://[profile@]bucket/key, naming one object (a key, not a
// prefix), with no credentials, query or fragment in the URL. Its delta is
// the URL with ".delta" appended, which names another key only when nothing
// follows the key.
func ValidatePersistURL(rawURL string) error {
	if !isS3URL(rawURL) {
		return errors.New("persist must be an s3:// URL")
	}
	if err := validateURL(rawURL); err != nil {
		return err
	}
	if strings.HasSuffix(rawURL, "/") {
		return errors.New("persist must name one object, not a prefix: s3://bucket/key")
	}
	if strings.ContainsAny(rawURL, "?#") {
		return errors.New("persist must be s3://bucket/key, with no query or fragment")
	}
	return nil
}

// validateGitURL admits the URLs clone can serve: http or https, and no
// userinfo — credentials ride a header, never a string that errors and logs
// echo verbatim.
func validateGitURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("malformed URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("URL scheme must be http or https, got %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return errors.New("URL must have a host")
	}
	if parsed.User != nil {
		return errors.New("URL must not carry credentials; pass an Authorization header instead")
	}
	return nil
}

func validatePath(path string) error {
	if path == "" {
		return nil
	}

	if filepath.IsAbs(path) {
		return errors.New("path must be relative, not absolute")
	}

	cleaned := filepath.Clean(path)
	if strings.HasPrefix(cleaned, "..") {
		return errors.New("path traversal not allowed")
	}

	if slices.Contains(strings.Split(path, "/"), "..") {
		return errors.New("path traversal not allowed")
	}

	return nil
}
