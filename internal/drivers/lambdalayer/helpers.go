package lambdalayer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	layerDescriptionLimit = 256
	markerPrefix          = "\n[praxis:owner="
	markerSeparator       = ";publication="
	markerSuffix          = "]"
)

// publicationMarker is recorded in the Lambda version description because
// PublishLayerVersion has no idempotency token or per-version tags. The owner
// marker scopes deletion to this Praxis object; the publication marker scopes
// ambiguous response recovery to a single Restate invocation.
type publicationMarker struct {
	owner       string
	publication string
}

func newPublicationMarker(managedKey, invocationID string) publicationMarker {
	return publicationMarker{
		owner:       layerMarkerHash(managedKey),
		publication: layerMarkerHash(managedKey + "\x00" + invocationID),
	}
}

func layerMarkerHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (m publicationMarker) suffix() string {
	return markerPrefix + m.owner + markerSeparator + m.publication + markerSuffix
}

func maxUserLayerDescriptionLength() int {
	return layerDescriptionLimit - utf8.RuneCountInString(newPublicationMarker("", "").suffix())
}

func descriptionWithPublicationMarker(description string, marker publicationMarker) (string, error) {
	if utf8.RuneCountInString(description) > maxUserLayerDescriptionLength() {
		return "", fmt.Errorf("description exceeds %d characters reserved for Praxis publication tracking", maxUserLayerDescriptionLength())
	}
	return description + marker.suffix(), nil
}

// splitPublicationMarker removes only a well-formed internal suffix. The
// reserved format is not part of the user's Lambda layer description.
func splitPublicationMarker(description string) (string, publicationMarker, bool) {
	start := strings.LastIndex(description, markerPrefix)
	if start < 0 || !strings.HasSuffix(description, markerSuffix) {
		return description, publicationMarker{}, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(description[start:], markerPrefix), markerSuffix)
	owner, publication, ok := strings.Cut(body, markerSeparator)
	if !ok || !validMarkerHash(owner) || !validMarkerHash(publication) {
		return description, publicationMarker{}, false
	}
	return description[:start], publicationMarker{owner: owner, publication: publication}, true
}

func validMarkerHash(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func applyDefaults(s LambdaLayerSpec) LambdaLayerSpec {
	if s.Permissions == nil {
		s.Permissions = &PermissionsSpec{}
	} else {
		p := normalizePermissions(*s.Permissions)
		s.Permissions = &p
	}
	if s.CompatibleRuntimes == nil {
		s.CompatibleRuntimes = []string{}
	} else {
		s.CompatibleRuntimes = append([]string(nil), s.CompatibleRuntimes...)
		slices.Sort(s.CompatibleRuntimes)
	}
	if s.CompatibleArchitectures == nil {
		s.CompatibleArchitectures = []string{}
	} else {
		s.CompatibleArchitectures = append([]string(nil), s.CompatibleArchitectures...)
		slices.Sort(s.CompatibleArchitectures)
	}
	return s
}
func validateProvisionSpec(s LambdaLayerSpec) error {
	if strings.TrimSpace(s.Region) == "" {
		return fmt.Errorf("region is required")
	}
	if strings.TrimSpace(s.LayerName) == "" {
		return fmt.Errorf("layerName is required")
	}
	if utf8.RuneCountInString(s.Description) > maxUserLayerDescriptionLength() {
		return fmt.Errorf("description exceeds %d characters reserved for Praxis publication tracking", maxUserLayerDescriptionLength())
	}
	return validateCode(s.Code)
}
func layerContentChanged(a, b CodeSpec) bool {
	if (a.S3 == nil) != (b.S3 == nil) {
		return true
	}
	if a.S3 != nil && b.S3 != nil && *a.S3 != *b.S3 {
		return true
	}
	return a.ZipFile != b.ZipFile
}
func layerMetadataChanged(a, b LambdaLayerSpec) bool {
	return a.Description != b.Description || a.LicenseInfo != b.LicenseInfo || !slices.Equal(a.CompatibleRuntimes, b.CompatibleRuntimes) || !slices.Equal(a.CompatibleArchitectures, b.CompatibleArchitectures)
}
func specFromObserved(o ObservedState) LambdaLayerSpec {
	p := o.Permissions
	return applyDefaults(LambdaLayerSpec{LayerName: o.LayerName, Description: o.Description, CompatibleRuntimes: append([]string(nil), o.CompatibleRuntimes...), CompatibleArchitectures: append([]string(nil), o.CompatibleArchitectures...), LicenseInfo: o.LicenseInfo, Permissions: &p})
}
func outputsFromObserved(o ObservedState) LambdaLayerOutputs {
	return LambdaLayerOutputs{LayerArn: o.LayerArn, LayerVersionArn: o.LayerVersionArn, LayerName: o.LayerName, Version: o.Version, CodeSize: o.CodeSize, CodeSha256: o.CodeSha256, CreatedDate: o.CreatedDate}
}
func desiredPermissions(s LambdaLayerSpec) PermissionsSpec {
	if s.Permissions == nil {
		return PermissionsSpec{}
	}
	return normalizePermissions(*s.Permissions)
}
