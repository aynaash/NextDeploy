package nextcore

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// ServerActionsConfig is next.config's experimental.serverActions object, the
// part a runtime that serves Server Actions itself must honor.
type ServerActionsConfig struct {
	// BodySizeLimit is serverActions.bodySizeLimit in bytes, parsed as Next
	// parses it (bytes.parse: a number of bytes, or "500kb", "2 MB", …, with
	// 1024-based units). 0 means unset: Next's default, 1 MB, applies.
	BodySizeLimit int64 `json:"bodySizeLimit,omitempty"`
	// AllowedOrigins is serverActions.allowedOrigins: the extra origin hosts
	// ("my-proxy.com", "*.my-proxy.com") a Server Action may be posted from.
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`
}

// parseServerActionsConfig projects experimental.serverActions; nil when it
// is not an object (absent, or the pre-14 boolean flag) or sets neither field.
func parseServerActionsConfig(raw any) *ServerActionsConfig {
	values, isMap := raw.(map[string]any)
	if !isMap {
		return nil
	}

	config := &ServerActionsConfig{
		BodySizeLimit:  parseByteSize(values["bodySizeLimit"]),
		AllowedOrigins: getStringSliceFromMap(values, "allowedOrigins"),
	}
	if config.BodySizeLimit == 0 && len(config.AllowedOrigins) == 0 {
		return nil
	}

	return config
}

// byteSizePattern is the bytes package's parseRegExp, which Next uses for
// serverActions.bodySizeLimit.
var byteSizePattern = regexp.MustCompile(`(?i)^([-+]?\d+(?:\.\d+)?) *(kb|mb|gb|tb|pb)$`)

// leadingInteger is what JavaScript's parseInt(s, 10) reads: optional
// whitespace and sign, then digits.
var leadingInteger = regexp.MustCompile(`^\s*([-+]?\d+)`)

// The bytes package's units, powers of 1024.
const (
	byteUnitBase = 1024
	kibibyte     = byteUnitBase
	mebibyte     = kibibyte * byteUnitBase
	gibibyte     = mebibyte * byteUnitBase
	tebibyte     = gibibyte * byteUnitBase
	pebibyte     = tebibyte * byteUnitBase
)

// byteUnit is the size of one of the bytes package's units (kb…pb, already
// lower-cased).
func byteUnit(unit string) float64 {
	switch unit {
	case "kb":
		return kibibyte
	case "mb":
		return mebibyte
	case "gb":
		return gibibyte
	case "tb":
		return tebibyte
	default:
		return pebibyte
	}
}

// parseByteSize is the bytes package's parse as Next applies it to
// bodySizeLimit: a number is a byte count; a string is "<n><unit>" (units
// kb…pb, 1024-based, any case, optional spaces) or else the integer it
// starts with, in bytes. Anything else, or a size under one byte, is 0
// (unset), where Next would refuse the config at build.
func parseByteSize(raw any) int64 {
	var size float64

	switch val := raw.(type) {
	case float64:
		size = val
	case json.Number:
		parsed, err := val.Float64()
		if err != nil {
			return 0
		}

		size = parsed
	case int:
		size = float64(val)
	case string:
		size = parseByteSizeString(val)
	default:
		return 0
	}

	if math.IsNaN(size) || size < 1 || size > math.MaxInt64 {
		return 0
	}

	return int64(math.Floor(size))
}

func parseByteSizeString(text string) float64 {
	if match := byteSizePattern.FindStringSubmatch(text); match != nil {
		number, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			return 0
		}

		return number * byteUnit(strings.ToLower(match[2]))
	}

	match := leadingInteger.FindStringSubmatch(text)
	if match == nil {
		return 0
	}

	number, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0
	}

	return number
}
