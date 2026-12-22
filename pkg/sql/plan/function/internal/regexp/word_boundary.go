// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package regexp

import "unicode"

// CompileWithLineModeAndUnicodeWordBoundary compiles a matcher whose word
// boundaries use the compatibility engine's Unicode word classification. The
// immutable policies are set before the matcher is published to callers.
func CompileWithLineModeAndUnicodeWordBoundary(expr string, mode LineMode) (*Regexp, error) {
	re, err := CompileWithLineMode(expr, mode)
	if err != nil {
		return nil, err
	}
	re.unicodeWordBoundary = true
	return re, nil
}

// isUnicodeWordChar mirrors regexp2's UTS#18 simple-word classification.
func isUnicodeWordChar(r rune) bool {
	return unicode.In(r,
		unicode.Categories["L"], unicode.Categories["Mn"],
		unicode.Categories["Nd"], unicode.Categories["Pc"]) || r == '\u200C' || r == '\u200D'
}
