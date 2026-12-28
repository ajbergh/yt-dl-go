package main

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	buildVersion = "dev"
	buildCommit  = "unknown"
	buildDate    = "unknown"
)

type buildInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

func currentBuildInfo() buildInfo {
	return buildInfo{
		Version: strings.TrimSpace(buildVersion),
		Commit:  strings.TrimSpace(buildCommit),
		Date:    strings.TrimSpace(buildDate),
	}
}

var semverPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z.-]+))?(?:\+([0-9A-Za-z.-]+))?$`)

type semanticVersion struct {
	major, minor, patch int
	prerelease          string
}

func validPrerelease(value string) bool {
	if value == "" {
		return true
	}
	for _, identifier := range strings.Split(value, ".") {
		if identifier == "" {
			return false
		}
		numeric := true
		for _, r := range identifier {
			if r >= '0' && r <= '9' {
				continue
			}
			numeric = false
			if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '-' {
				continue
			}
			return false
		}
		if numeric && len(identifier) > 1 && identifier[0] == '0' {
			return false
		}
	}
	return true
}

func validBuildMetadata(value string) bool {
	if value == "" {
		return true
	}
	for _, identifier := range strings.Split(value, ".") {
		if identifier == "" {
			return false
		}
		for _, r := range identifier {
			if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '-' {
				continue
			}
			return false
		}
	}
	return true
}

func parseSemanticVersion(value string) (semanticVersion, bool) {
	match := semverPattern.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil {
		return semanticVersion{}, false
	}
	major, err1 := strconv.Atoi(match[1])
	minor, err2 := strconv.Atoi(match[2])
	patch, err3 := strconv.Atoi(match[3])
	if err1 != nil || err2 != nil || err3 != nil || !validPrerelease(match[4]) || !validBuildMetadata(match[5]) {
		return semanticVersion{}, false
	}
	return semanticVersion{major: major, minor: minor, patch: patch, prerelease: match[4]}, true
}

func compareNumericIdentifiers(left, right string) int {
	if len(left) != len(right) {
		if len(left) < len(right) {
			return -1
		}
		return 1
	}
	if left < right {
		return -1
	}
	if left > right {
		return 1
	}
	return 0
}

func comparePrereleases(left, right string) int {
	if left == right {
		return 0
	}
	if left == "" {
		return 1
	}
	if right == "" {
		return -1
	}
	leftParts := strings.Split(left, ".")
	rightParts := strings.Split(right, ".")
	limit := min(len(leftParts), len(rightParts))
	for i := 0; i < limit; i++ {
		a, b := leftParts[i], rightParts[i]
		if a == b {
			continue
		}
		aNumeric := isNumericIdentifier(a)
		bNumeric := isNumericIdentifier(b)
		switch {
		case aNumeric && bNumeric:
			if result := compareNumericIdentifiers(a, b); result != 0 {
				return result
			}
		case aNumeric:
			return -1
		case bNumeric:
			return 1
		case a < b:
			return -1
		default:
			return 1
		}
	}
	if len(leftParts) < len(rightParts) {
		return -1
	}
	if len(leftParts) > len(rightParts) {
		return 1
	}
	return 0
}

func isNumericIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func compareSemanticVersions(left, right string) (int, bool) {
	a, okA := parseSemanticVersion(left)
	b, okB := parseSemanticVersion(right)
	if !okA || !okB {
		return 0, false
	}
	if a.major != b.major {
		if a.major < b.major {
			return -1, true
		}
		return 1, true
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1, true
		}
		return 1, true
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1, true
		}
		return 1, true
	}
	return comparePrereleases(a.prerelease, b.prerelease), true
}
