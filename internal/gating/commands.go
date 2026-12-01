package gating

var deniedCommands = [][]string{
	{"git", "push"}, {"gh", "pr", "create"}, {"gh", "pr", "comment"},
	{"git", "reset", "--hard"}, {"git", "rebase"}, {"npm", "publish"}, {"cargo", "publish"},
	{"twine", "upload"}, {"python", "-m", "twine", "upload"}, {"sudo"},
	{"chmod", "777"},
}

func DeniedCommands() [][]string { return deniedCommands }
