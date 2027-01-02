// The code in this file is taken and adapated from gorilla/mux package.

// Copyright (c) 2012-2018 The Gorilla Authors. All rights reserved.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are
// met:
//
// 	 * Redistributions of source code must retain the above copyright
// notice, this list of conditions and the following disclaimer.
// 	 * Redistributions in binary form must reproduce the above
// copyright notice, this list of conditions and the following disclaimer
// in the documentation and/or other materials provided with the
// distribution.
// 	 * Neither the name of Google Inc. nor the names of its
// contributors may be used to endorse or promote products derived from
// this software without specific prior written permission.
//
// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
// "AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
// LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
// A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
// OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
// SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
// LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
// DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
// THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
// (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
// OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

package mux

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// defaultVarPattern is the pattern of a variable without one of its own.
const defaultVarPattern = "[^/]+"

func newRouteRegexp(path string) (*routeRegexp, error) {
	// Check if it is well-formed.
	idxs, errBraces := braceIndices(path)
	if errBraces != nil {
		return nil, errBraces
	}
	// Backup the original.
	template := path
	// Now let's parse it.
	varsN := make([]string, len(idxs)/2)
	varsR := make([]*regexp.Regexp, len(idxs)/2)
	pattern := bytes.NewBufferString("")
	pattern.WriteByte('^')
	reverse := bytes.NewBufferString("")
	literals := make([]string, 0, len(idxs)/2+1)
	var end int
	var err error
	for i := 0; i < len(idxs); i += 2 {
		// Set all values we are interested in.
		raw := path[end:idxs[i]]
		literals = append(literals, raw)
		end = idxs[i+1]
		parts := strings.SplitN(path[idxs[i]+1:end-1], ":", 2)
		name := parts[0]
		patt := defaultVarPattern
		if len(parts) == 2 {
			patt = parts[1]
		}
		// Name or pattern can't be empty.
		if name == "" || patt == "" {
			return nil, fmt.Errorf("mux: missing name or pattern in %q",
				path[idxs[i]:end])
		}
		// Build the regexp pattern.
		fmt.Fprintf(pattern, "%s(?P<%s>%s)", regexp.QuoteMeta(raw), varGroupName(i/2), patt)

		// Build the reverse template.
		fmt.Fprintf(reverse, "%s%%s", raw)

		// Append variable name and compiled pattern.
		varsN[i/2] = name
		varsR[i/2], err = regexp.Compile(varRegexp(patt))
		if err != nil {
			return nil, err
		}
	}
	// Add the remaining.
	raw := path[end:]
	literals = append(literals, raw)
	pattern.WriteString(regexp.QuoteMeta(raw))

	pattern.WriteByte('$')

	// Compile full regexp.
	reg, errCompile := regexp.Compile(pattern.String())
	if errCompile != nil {
		return nil, errCompile
	}

	// Check for capturing groups which used to work in older versions
	if reg.NumSubexp() != len(idxs)/2 {
		panic(fmt.Sprintf("route %s contains capture groups in its regexp. ", template) +
			"Only non-capturing groups are accepted: e.g. (?:pattern) instead of (pattern)")
	}

	// Done!
	return &routeRegexp{
		template: template,
		regexp:   reg,
		literals: literals,
		reverse:  reverse.String(),
		varsN:    varsN,
		varsR:    varsR,
	}, nil
}

// routeRegexp stores a regexp to match a host or path and information to
// collect and validate route variables.
type routeRegexp struct {
	// The unmodified template.
	template string

	// Expanded regexp.
	regexp *regexp.Regexp
	// Text before, between and after the variables.
	literals []string
	// Reverse template.
	reverse string
	// Variable names.
	varsN []string
	// Variable regexps (validators).
	varsR []*regexp.Regexp
}

// hasLiterals reports whether path has the text of the route around its
// variables, without which the regexp cannot match. It costs less than the
// regexp, which reads all of a long path.
func (route *routeRegexp) hasLiterals(path string) bool {
	if !strings.HasPrefix(path, route.literals[0]) || !strings.HasSuffix(path, route.literals[len(route.literals)-1]) {
		return false
	}
	for _, literal := range route.literals {
		if !strings.Contains(path, literal) {
			return false
		}
	}
	return true
}

// varGroupName builds a capturing group name for the indexed variable.
func varGroupName(idx int) string {
	return "v" + strconv.Itoa(idx)
}

// varRegexp builds the regexp that validates the value of a variable.
func varRegexp(pattern string) string {
	return "^" + pattern + "$"
}

// braceIndices returns the first level curly brace indices from a string.
// It returns an error in case of unbalanced braces.
func braceIndices(s string) ([]int, error) {
	var level, idx int
	var idxs []int
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			if level++; level == 1 {
				idx = i
			}
		case '}':
			if level--; level == 0 {
				idxs = append(idxs, idx, i+1)
			} else if level < 0 {
				return nil, fmt.Errorf("mux: unbalanced braces in %q", s)
			}
		}
	}
	if level != 0 {
		return nil, fmt.Errorf("mux: unbalanced braces in %q", s)
	}
	return idxs, nil
}

// hasDotSegment reports whether a variable would get the path segment "." or
// ".." from path, alone or in a value of several segments. A variable with its
// own pattern may still be a single ".", as for the separator {sep:[.-]}.
func (route *routeRegexp) hasDotSegment(path string) bool {
	if !strings.Contains(path, ".") {
		return false
	}
	matches := route.regexp.FindStringSubmatchIndex(path)
	for i, validator := range route.varsR {
		value := path[matches[2*i+2]:matches[2*i+3]]
		if value == "." && validator.String() != varRegexp(defaultVarPattern) {
			continue
		}
		for segment := range strings.SplitSeq(value, "/") {
			if segment == "." || segment == ".." {
				return true
			}
		}
	}
	return false
}

func (route *routeRegexp) extractRouteParams(path string, routeParams *RouteParams) {
	matches := route.regexp.FindStringSubmatchIndex(path)
	if len(matches) > 0 {
		extractVars(path, matches, route.varsN, routeParams.Vars)
	}
}

func extractVars(input string, matches []int, names []string, output map[string]string) {
	for i, name := range names {
		output[name] = input[matches[2*i+2]:matches[2*i+3]]
	}
}
