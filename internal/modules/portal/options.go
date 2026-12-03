package portal

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// OptionsFromEnv reads only operator configuration already present in the
// process; it never loads files or aliases the OTP encryption key.
func OptionsFromEnv() (Options, error) {
	options := Options{PublicOrigin: os.Getenv("PORTAL_PUBLIC_ORIGIN"), NotipayOrigin: os.Getenv("PORTAL_NOTIPAY_ORIGIN"), CurrentKeyVersion: 1, Keys: map[int][]byte{}}
	for _, setting := range []struct {
		name  string
		value *int
		max   int
	}{{"PORTAL_CHECKOUT_BROWSER_LIMIT", &options.CheckoutBrowserLimit, 1000}, {"PORTAL_CHECKOUT_IP_LIMIT", &options.CheckoutIPLimit, 10000}} {
		if raw := os.Getenv(setting.name); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 1 || value > setting.max {
				return options, errors.New("invalid " + setting.name)
			}
			*setting.value = value
		}
	}
	if raw := os.Getenv("PORTAL_TRUSTED_PROXY_CIDRS"); raw != "" {
		for _, cidr := range strings.Split(raw, ",") {
			options.TrustedProxyCIDRs = append(options.TrustedProxyCIDRs, strings.TrimSpace(cidr))
		}
	}
	if value := os.Getenv("PORTAL_SECRETS_KEY_VERSION"); value != "" {
		version, err := strconv.Atoi(value)
		if err != nil || version < 1 {
			return options, errors.New("invalid PORTAL_SECRETS_KEY_VERSION")
		}
		options.CurrentKeyVersion = version
	}
	var err error
	options.Keys[options.CurrentKeyVersion], err = base64.StdEncoding.DecodeString(os.Getenv("PORTAL_SECRETS_KEY"))
	if err != nil || len(options.Keys[options.CurrentKeyVersion]) != 32 {
		return options, errors.New("PORTAL_SECRETS_KEY must be base64 encoding exactly 32 bytes")
	}
	if previous := os.Getenv("PORTAL_SECRETS_PREVIOUS_KEYS"); previous != "" {
		var versions map[int]string
		if json.Unmarshal([]byte(previous), &versions) != nil {
			return options, errors.New("invalid PORTAL_SECRETS_PREVIOUS_KEYS")
		}
		for version, encoded := range versions {
			key, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil || version < 1 || version == options.CurrentKeyVersion || len(key) != 32 {
				return options, errors.New("invalid previous portal key version")
			}
			options.Keys[version] = key
		}
	}
	if value := os.Getenv("PORTAL_BROWSER_MAX_AGE"); value != "" {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds < 3600 || seconds > 365*24*60*60 {
			return options, errors.New("PORTAL_BROWSER_MAX_AGE must contain seconds between one hour and one year")
		}
		options.BrowserMaxAge = time.Duration(seconds) * time.Second
	}
	return options, nil
}
