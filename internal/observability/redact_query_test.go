package observability

import "testing"

func TestRedactQueryHidesCredentials(t *testing.T) {
	cases := map[string]string{
		"embedded=1&id_token=eyJabc.def.ghi&host=abc": "embedded=1&id_token=REDACTED&host=abc",
		"hmac=8481&shop=a.example.com":                "hmac=REDACTED&shop=a.example.com",
		"code=xyz&state=s1":                           "code=REDACTED&state=s1",
		"Access_Token=t&refresh_token=r":              "Access_Token=REDACTED&refresh_token=REDACTED",
		"id%5Ftoken=t":                                "id%5Ftoken=REDACTED",
		"select=*&order=id.desc":                      "select=*&order=id.desc",
		"flag&apikey=k":                               "flag&apikey=REDACTED",
		"":                                            "",
	}
	for in, want := range cases {
		if got := RedactQuery(in); got != want {
			t.Errorf("RedactQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactURLHidesQueryAndFragment(t *testing.T) {
	cases := map[string]string{
		"https://a.example.com/?embedded=1&id_token=abc": "https://a.example.com/?embedded=1&id_token=REDACTED",
		"https://a.example.com/cb#access_token=abc&x=1":  "https://a.example.com/cb#access_token=REDACTED&x=1",
		"https://a.example.com/plain":                    "https://a.example.com/plain",
	}
	for in, want := range cases {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}
