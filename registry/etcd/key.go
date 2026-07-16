package etcd

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/CXeon/tiles/registry"
)

const instancesSegment = "instances"

type serviceKey struct {
	Company string
	Project string
	Service string
}

func encodeRequired(kind, value string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("%w: %s is empty", registry.ErrInvalidEndpoint, kind)
	}
	return url.PathEscape(value), nil
}

func encodeSegments(values ...string) (string, error) {
	encoded := make([]string, len(values))
	for i, value := range values {
		segment, err := encodeRequired(fmt.Sprintf("key segment %d", i), value)
		if err != nil {
			return "", err
		}
		encoded[i] = segment
	}
	return strings.Join(encoded, "/"), nil
}

func buildInstanceKey(endpoint registry.Endpoint) (string, error) {
	return encodeSegments(
		endpoint.Env,
		endpoint.Cluster,
		endpoint.Company,
		endpoint.Project,
		string(endpoint.Protocol),
		endpoint.Color,
		endpoint.Service,
		instancesSegment,
		endpoint.InstanceID,
	)
}

func buildProjectPrefix(endpoint registry.Endpoint, scope registry.DiscoveryScope) (string, error) {
	prefix, err := encodeSegments(
		endpoint.Env,
		endpoint.Cluster,
		scope.Company,
		scope.Project,
		string(endpoint.Protocol),
		endpoint.Color,
	)
	if err != nil {
		return "", err
	}
	return prefix + "/", nil
}

func buildServicePrefix(endpoint registry.Endpoint, scope registry.DiscoveryScope, service string) (string, error) {
	prefix, err := encodeSegments(
		endpoint.Env,
		endpoint.Cluster,
		scope.Company,
		scope.Project,
		string(endpoint.Protocol),
		endpoint.Color,
		service,
		instancesSegment,
	)
	if err != nil {
		return "", err
	}
	return prefix + "/", nil
}

func parseInstanceKey(key string) (serviceKey, string, error) {
	parts := strings.Split(key, "/")
	if len(parts) != 9 || parts[7] != instancesSegment {
		return serviceKey{}, "", fmt.Errorf("invalid instance key %q", key)
	}

	decoded := make([]string, len(parts))
	for i, part := range parts {
		value, err := url.PathUnescape(part)
		if err != nil {
			return serviceKey{}, "", fmt.Errorf("invalid instance key segment %q: %w", part, err)
		}
		if value == "" {
			return serviceKey{}, "", fmt.Errorf("invalid empty instance key segment %q", part)
		}
		decoded[i] = value
	}

	return serviceKey{
		Company: decoded[2],
		Project: decoded[3],
		Service: decoded[6],
	}, decoded[8], nil
}
