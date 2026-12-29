package person

import (
	"slices"
	"strings"
)

// Country is a choice in the form.
type Country struct{ Code, Name string }

// Countries are the EU, the other EEA states and the UK. Switzerland is left
// out until there is a letter that cites Swiss law.
var Countries = []Country{
	{"AT", "Austria"}, {"BE", "Belgium"}, {"BG", "Bulgaria"}, {"HR", "Croatia"}, {"CY", "Cyprus"},
	{"CZ", "Czechia"}, {"DK", "Denmark"}, {"EE", "Estonia"}, {"FI", "Finland"}, {"FR", "France"},
	{"DE", "Germany"}, {"GR", "Greece"}, {"HU", "Hungary"}, {"IS", "Iceland"}, {"IE", "Ireland"},
	{"IT", "Italy"}, {"LV", "Latvia"}, {"LI", "Liechtenstein"}, {"LT", "Lithuania"}, {"LU", "Luxembourg"},
	{"MT", "Malta"}, {"NL", "Netherlands"}, {"NO", "Norway"}, {"PL", "Poland"}, {"PT", "Portugal"},
	{"RO", "Romania"}, {"SK", "Slovakia"}, {"SI", "Slovenia"}, {"ES", "Spain"}, {"SE", "Sweden"},
	{"GB", "United Kingdom"},
}

// CountryName returns the name for a code, or "" for a country that isn't
// offered.
func CountryName(code string) string {
	i := slices.IndexFunc(Countries, func(c Country) bool { return strings.EqualFold(c.Code, code) })
	if i < 0 {
		return ""
	}
	return Countries[i].Name
}

// UK reports whether UK law applies instead of EU law.
func UK(code string) bool { return strings.EqualFold(code, "GB") }
