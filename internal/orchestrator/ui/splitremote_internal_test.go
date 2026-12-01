package ui

import "testing"

func TestSplitRemote_OnlyAcceptsGitHubDotCom(t *testing.T) {
	cases := []struct {
		name              string
		remote            string
		wantOwner, wantNm string
	}{
		{"canonical", "https://github.com/acme/widgets", "acme", "widgets"},
		{"trailing slash", "https://github.com/acme/widgets/", "acme", "widgets"},
		{"http scheme", "http://github.com/acme/widgets", "acme", "widgets"},

		{"look-alike host", "https://github.com.evil.example/acme/widgets", "", ""},
		{"prefix look-alike", "https://notgithub.com/acme/widgets", "", ""},
		{"subdomain", "https://evil.github.com.co/acme/widgets", "", ""},
		{"unrelated host", "https://evil.example/acme/widgets", "", ""},
		{"gitlab", "https://gitlab.com/acme/widgets", "", ""},
		{"no host at all", "acme/widgets", "", ""},
		{"deep path", "https://evil.example/a/b/acme/widgets", "", ""},

		{"owner only", "https://github.com/acme", "", ""},
		{"empty path", "https://github.com/", "", ""},
		{"extra segments", "https://github.com/acme/widgets/tree/main", "", ""},
		{"empty segment", "https://github.com//widgets", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			owner, name := splitRemote(c.remote)
			if owner != c.wantOwner || name != c.wantNm {
				t.Errorf("splitRemote(%q) = (%q, %q), want (%q, %q)",
					c.remote, owner, name, c.wantOwner, c.wantNm)
			}
		})
	}
}

func TestSplitRemote_SSHFormIsNotSilentlyAccepted(t *testing.T) {
	owner, name := splitRemote("git@github.com:acme/widgets.git")
	if owner != "" || name != "" {
		t.Errorf("splitRemote(scp-style) = (%q, %q); want empty so the caller "+
			"reports it rather than deriving a repository by guesswork", owner, name)
	}
}
