// Package configdist defines the keyspace, release manifest and payload
// encoding shared by the etcd configuration publisher and runtime client.
package configdist

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// RootPrefix is the etcd key prefix for all configuration distribution data.
const RootPrefix = "/tiles/config/v1"

const (
	defaultColor     = "clear"
	defaultNamespace = "application"

	activeSegment   = "active"
	manifestSegment = "manifest"
	releasesSegment = "releases"
)

var (
	// ErrInvalidScope reports a scope with empty or malformed dimensions.
	ErrInvalidScope = errors.New("invalid configuration scope")
	// ErrInvalidRelease reports a release id that is not a lowercase git object id.
	ErrInvalidRelease = errors.New("invalid configuration release")

	// scopeSegmentPattern also rejects the special path segments "." and ".."
	// because the first character must be alphanumeric.
	scopeSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	releaseIDPattern    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// ProjectScope identifies one project's configuration subtree in the keyspace.
type ProjectScope struct {
	Env     string `json:"env"`
	Cluster string `json:"cluster"`
	Company string `json:"company"`
	Project string `json:"project"`
}

// RuntimeScope identifies one service configuration file within a project release.
type RuntimeScope struct {
	ProjectScope
	Service   string `json:"service"`
	Color     string `json:"color"`
	Namespace string `json:"namespace"`
}

func validateScopeSegment(kind, value string) error {
	if value == "" {
		return fmt.Errorf("%w: %s is empty", ErrInvalidScope, kind)
	}
	if !scopeSegmentPattern.MatchString(value) {
		return fmt.Errorf("%w: %s %q has illegal characters", ErrInvalidScope, kind, value)
	}
	return nil
}

func (s ProjectScope) validate() error {
	for _, segment := range []struct{ kind, value string }{
		{"env", s.Env},
		{"cluster", s.Cluster},
		{"company", s.Company},
		{"project", s.Project},
	} {
		if err := validateScopeSegment(segment.kind, segment.value); err != nil {
			return err
		}
	}
	return nil
}

// Normalize fills the default color and namespace and validates every dimension.
func (s RuntimeScope) Normalize() (RuntimeScope, error) {
	if s.Color == "" {
		s.Color = defaultColor
	}
	if s.Namespace == "" {
		s.Namespace = defaultNamespace
	}
	if err := s.ProjectScope.validate(); err != nil {
		return RuntimeScope{}, err
	}
	for _, segment := range []struct{ kind, value string }{
		{"service", s.Service},
		{"color", s.Color},
		{"namespace", s.Namespace},
	} {
		if err := validateScopeSegment(segment.kind, segment.value); err != nil {
			return RuntimeScope{}, err
		}
	}
	return s, nil
}

func validateReleaseID(releaseID string) error {
	if !releaseIDPattern.MatchString(releaseID) {
		return fmt.Errorf("%w: release id is not a lowercase git object id", ErrInvalidRelease)
	}
	return nil
}

// joinKey escapes every dimension independently so unescaped input never
// reaches the key builder.
func joinKey(segments ...string) string {
	escaped := make([]string, len(segments))
	for i, segment := range segments {
		escaped[i] = url.PathEscape(segment)
	}
	return RootPrefix + "/" + strings.Join(escaped, "/")
}

// ActiveKey returns the key holding the project's currently active release id.
func ActiveKey(scope ProjectScope) (string, error) {
	if err := scope.validate(); err != nil {
		return "", err
	}
	return joinKey(scope.Env, scope.Cluster, scope.Company, scope.Project, activeSegment), nil
}

// ManifestKey returns the key holding a release's manifest document.
func ManifestKey(scope ProjectScope, releaseID string) (string, error) {
	if err := scope.validate(); err != nil {
		return "", err
	}
	if err := validateReleaseID(releaseID); err != nil {
		return "", err
	}
	return joinKey(scope.Env, scope.Cluster, scope.Company, scope.Project, releasesSegment, releaseID, manifestSegment), nil
}

// ConfigKey returns the key holding one service configuration file of a release.
func ConfigKey(scope RuntimeScope, releaseID string) (string, error) {
	normalized, err := scope.Normalize()
	if err != nil {
		return "", err
	}
	if err := validateReleaseID(releaseID); err != nil {
		return "", err
	}
	return joinKey(
		normalized.Env,
		normalized.Cluster,
		normalized.Company,
		normalized.Project,
		releasesSegment,
		releaseID,
		normalized.Service,
		normalized.Color,
		normalized.Namespace,
	), nil
}
