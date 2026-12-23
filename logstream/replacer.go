// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package logstream

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

const (
	maskedStr = "**************"
	trueValue = "true"
)

// replacer wraps a stream writer with a replacer
type replacer struct {
	w Writer
	r *strings.Replacer
}

// Helper function to check if a string contains any shell special characters
func containsShellSpecialChars(s string) bool {
	specialChars := []string{"$", "\\", "`", "!", "*", "&", "|", ";", "<", ">", "(", ")", "[", "]", "{", "}", "~"}
	for _, char := range specialChars {
		if strings.Contains(s, char) {
			return true
		}
	}
	return false
}

const (
	minSecretLength = 2 // Minimum length for a secret to be considered for masking
)

func jsonSecretVariant(secret string) string {
	encoded, err := json.Marshal(secret)
	if err != nil {
		return ""
	}

	variant := string(encoded[1 : len(encoded)-1])
	if variant == secret || len(variant) < minSecretLength {
		return ""
	}
	return variant
}

// Helper function to check if a string is likely a JSON object
func isLikelyJSONObject(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) > 4 &&
		strings.HasPrefix(s, "{") &&
		strings.HasSuffix(s, "}") &&
		strings.Contains(s, `":`) // JSON key-value separator
}

// Helper function to generate variants of a string that may appear in shell output
func createSecretVariants(original string) []string { //nolint:funlen,gocyclo
	// Include the original string
	variants := []string{original}

	// Skip further processing for short strings
	if len(original) <= minSecretLength {
		return variants
	}

	// Used to track unique variants
	uniq := make(map[string]bool)
	uniq[original] = true

	// 1. Handle double quote stripping
	if strings.Contains(original, "\"") {
		doubleQuoteStripped := strings.Replace(original, "\"", "", -1)
		if !uniq[doubleQuoteStripped] && len(doubleQuoteStripped) > minSecretLength {
			variants = append(variants, doubleQuoteStripped)
			uniq[doubleQuoteStripped] = true
		}
	}

	// 2. Handle single quote stripping
	if strings.Contains(original, "'") {
		singleQuoteStripped := strings.Replace(original, "'", "", -1)
		if !uniq[singleQuoteStripped] && len(singleQuoteStripped) > minSecretLength {
			variants = append(variants, singleQuoteStripped)
			uniq[singleQuoteStripped] = true
		}
	}

	// 3. Handle escaped quote stripping
	if strings.Contains(original, "\\\"") {
		escapedQuoteStripped := strings.Replace(original, "\\\"", "", -1)
		if !uniq[escapedQuoteStripped] && len(escapedQuoteStripped) > minSecretLength {
			variants = append(variants, escapedQuoteStripped)
			uniq[escapedQuoteStripped] = true
		}
	}

	// 4. Special JSON handling
	if isLikelyJSONObject(original) {
		// Handle removal of quotes around JSON keys and values
		noQuotesPattern := regexp.MustCompile(`\"([^\"]+)\"\\s*:`)
		noKeyQuotes := noQuotesPattern.ReplaceAllString(original, "$1:")

		valuePattern := regexp.MustCompile(`:\\s*\"([^\"]*)\"`)
		noValueQuotes := valuePattern.ReplaceAllString(noKeyQuotes, ":$1")

		if !uniq[noValueQuotes] && len(noValueQuotes) > minSecretLength {
			variants = append(variants, noValueQuotes)
			uniq[noValueQuotes] = true
		}

		// Handle whitespace compaction (JSON to compact)
		compacted := compactNonStringWhitespace(original)
		if !uniq[compacted] && len(compacted) > minSecretLength && compacted != original {
			variants = append(variants, compacted)
			uniq[compacted] = true
		}
	}

	// 5. Handle shell special character transformations
	if containsShellSpecialChars(original) {
		// Handle $ variable replacement
		if strings.Contains(original, "$") {
			varPattern := regexp.MustCompile(`\$\w+`)
			noVars := varPattern.ReplaceAllString(original, "")
			if !uniq[noVars] && len(noVars) > minSecretLength {
				variants = append(variants, noVars)
				uniq[noVars] = true
			}
		}

		// Handle command substitution removal
		if strings.Contains(original, "`") {
			cmdPattern := regexp.MustCompile("`[^`]+`")
			noCmds := cmdPattern.ReplaceAllString(original, "")
			if !uniq[noCmds] && len(noCmds) > minSecretLength {
				variants = append(variants, noCmds)
				uniq[noCmds] = true
			}
		}
	}

	// 6. URL encoding variants (from original implementation)
	urlEncoded := url.QueryEscape(original)
	if !uniq[urlEncoded] && len(urlEncoded) > minSecretLength {
		variants = append(variants, urlEncoded)
		uniq[urlEncoded] = true
	}

	// Also handle %20 style encoding (spaces as %20 instead of +)
	urlEncoded20 := strings.ReplaceAll(url.QueryEscape(original), "+", "%20")
	if !uniq[urlEncoded20] && len(urlEncoded20) > minSecretLength {
		variants = append(variants, urlEncoded20)
		uniq[urlEncoded20] = true
	}

	// Handle URL path encoding
	urlPathEncoded := url.PathEscape(original)
	if !uniq[urlPathEncoded] && len(urlPathEncoded) > minSecretLength {
		variants = append(variants, urlPathEncoded)
		uniq[urlPathEncoded] = true
	}

	return variants
}

// Helper to compact JSON by removing whitespace outside of strings
func compactNonStringWhitespace(jsonString string) string {
	var result strings.Builder
	inString := false

	for _, c := range jsonString {
		char := string(c)

		// Track if we're inside a string to preserve spaces there
		if char == "\"" {
			// Toggle string state, but handle escaped quotes
			if !inString {
				inString = true
			} else {
				// Check if this quote is escaped
				pos := result.Len() - 1
				if pos >= 0 && string(result.String()[pos]) != "\\" {
					inString = false
				}
			}
			result.WriteString(char)
		} else if !inString && (char == " " || char == "\n" || char == "\t" || char == "\r") {
			// Skip whitespace outside strings
			continue
		} else {
			result.WriteString(char)
		}
	}

	return result.String()
}

// NewReplacer returns a replacer that wraps io.Writer w.
// Uses basic secret masking without advanced variants for backward compatibility.
func NewReplacer(w Writer, secrets []string) Writer {
	return NewReplacerWithEnvs(w, secrets, nil)
}

// NewReplacerWithEnvs returns a replacer that wraps io.Writer w with environment variable support.
// If CI_ENABLE_EXTRA_CHARACTERS_SECRETS_MASKING is set to "true" in envs, uses advanced variant creation.
func NewReplacerWithEnvs(w Writer, secrets []string, envs map[string]string) Writer { //nolint:gocyclo
	// Check if advanced secret masking is enabled
	useAdvancedMasking := false
	if envs != nil {
		if val, ok := envs["CI_ENABLE_EXTRA_CHARACTERS_SECRETS_MASKING"]; ok && val == trueValue {
			useAdvancedMasking = true
		}
	}

	if useAdvancedMasking {
		// Advanced masking with variants and unique pattern tracking
		var oldnew []string
		uniqPatterns := make(map[string]bool)

		for _, secret := range secrets {
			if secret == "" {
				continue
			}

			for _, part := range strings.Split(secret, "\n") {
				part = strings.TrimSpace(part)

				// avoid masking empty or single character strings.
				if len(part) < minSecretLength {
					continue
				}

				// Use advanced variant creation with all transformations
				variants := createSecretVariants(part)
				if jsonVariant := jsonSecretVariant(part); jsonVariant != "" {
					variants = append(variants, jsonVariant)
				}

				// Add each unique variant to the replacer
				for _, variant := range variants {
					if !uniqPatterns[variant] && len(variant) >= minSecretLength {
						uniqPatterns[variant] = true
						oldnew = append(oldnew, variant, maskedStr)
					}
				}
			}
		}

		// Always return a replacer to ensure regex sanitization runs
		// Even with no explicit secrets, we still need to apply regex patterns
		if len(oldnew) == 0 {
			return &replacer{
				w: w,
				r: strings.NewReplacer(), // Empty replacer, but Write() still calls SanitizeTokens()
			}
		}
		return &replacer{
			w: w,
			r: strings.NewReplacer(oldnew...),
		}
	} else { //nolint:revive
		// Basic masking - original simple logic when FF is OFF
		var oldnew []string
		for _, secret := range secrets {
			if secret == "" {
				continue
			}

			for _, part := range strings.Split(secret, "\n") {
				part = strings.TrimSpace(part)

				// avoid masking empty or single character strings.
				if len(part) < 2 { //nolint:mnd
					continue
				}

				oldnew = append(oldnew, part, maskedStr)
				if jsonVariant := jsonSecretVariant(part); jsonVariant != "" {
					oldnew = append(oldnew, jsonVariant, maskedStr)
				}
			}
		}
		// Always return a replacer to ensure regex sanitization runs
		// Even with no explicit secrets, we still need to apply regex patterns
		if len(oldnew) == 0 {
			return &replacer{
				w: w,
				r: strings.NewReplacer(), // Empty replacer, but Write() still calls SanitizeTokens()
			}
		}
		return &replacer{
			w: w,
			r: strings.NewReplacer(oldnew...),
		}
	}
}

// Write writes p to the base writer. The method scans for any
// sensitive data in p and masks before writing.
func (r *replacer) Write(p []byte) (n int, err error) {
	message := string(p)

	// Step 1: Explicit secret masking (existing behavior)
	message = r.r.Replace(message)

	// Step 2: Regex pattern masking (NEW - ported from delegate)
	message = SanitizeTokens(message)

	_, err = r.w.Write([]byte(message))
	return len(p), err
}

// Open opens the base writer.
func (r *replacer) Open() error {
	return r.w.Open()
}

func (r *replacer) Start() {
	r.w.Start()
}

// Close closes the base writer.
func (r *replacer) Close() error {
	return r.w.Close()
}

func (r *replacer) Error() error {
	return r.w.Error()
}

func (r *replacer) LogServiceStats() Stats {
	if p, ok := r.w.(StatsProvider); ok {
		return p.LogServiceStats()
	}
	return Stats{}
}
