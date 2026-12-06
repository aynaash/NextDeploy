package cmd

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// rootGuideUser is the login user the guide creates. It must not be
// "nextdeploy": prepare creates that as the daemon's unprivileged system user,
// and giving it a shell and sudo would undo that isolation.
const rootGuideUser = "deploy"

// prepareRootGuideTemplate is the text of rootLoginSetupGuide. Arguments:
// 1 the deploy user, 2 the root ssh command, 3 the deploy-user ssh command,
// 4 the server's name in nextdeploy.yml.
const prepareRootGuideTemplate = `
Your server only lets you in as root, so I stopped. Running everything as root
means one leaked key owns the whole box. Instead, make a %[1]s user once.
It takes about a minute.

1. From your machine, paste this whole block. It logs in as root one last time
   and sets up %[1]s:

%[2]s 'bash -s' <<'SETUP'
set -e
command -v sudo >/dev/null || { apt-get update && apt-get install -y sudo; }
id %[1]s >/dev/null 2>&1 || useradd -m -s /bin/bash %[1]s
install -d -m 700 -o %[1]s -g %[1]s /home/%[1]s/.ssh
install -m 600 -o %[1]s -g %[1]s /root/.ssh/authorized_keys /home/%[1]s/.ssh/authorized_keys
f=$(mktemp) && echo '%[1]s ALL=(ALL) NOPASSWD:ALL' > "$f"
visudo -cf "$f" && install -m 440 "$f" /etc/sudoers.d/%[1]s && rm -f "$f"
SETUP

   This copies root's SSH keys to %[1]s. If your provider added keys you don't
   use, remove them from /home/%[1]s/.ssh/authorized_keys.

2. Check that it works. You should see "ok":

   %[3]s sudo -n true && echo ok

3. In nextdeploy.yml, change this server's username to %[1]s:

   servers:
     - name: %[4]s
       username: %[1]s    # was: root

4. Run nextdeploy prepare again.

Once step 2 works you can turn off root logins. Log in as %[1]s, set
"PermitRootLogin no" in /etc/ssh/sshd_config, and run "sudo systemctl reload ssh".
Keep that session open until a fresh login as %[1]s works.

If you really want to provision as root, run: nextdeploy prepare --allow-root
`

// rootLoginSetupGuide is printed when prepare refuses a root SSH login. It
// gives the exact, copy-pasteable steps to create a sudo-capable deploy user
// for this server, so a fresh root-only VPS isn't a dead end.
//
// The pasted block is flush-left on purpose: a heredoc terminator only works
// at the start of a line, and an indented "SETUP" would leave the shell
// waiting for input. The server-side commands are safe to run twice, and the
// sudoers file is checked with visudo before it's installed: a broken sudoers
// file locks sudo out for every user on the box.
func rootLoginSetupGuide(server *config.ServerConfig) string {
	user := rootGuideUser

	port := server.Port
	if port == 0 {
		port = prepareDefaultSSHPort
	}

	keyFlag := ""
	if server.KeyPath != "" {
		keyFlag = " -i " + shellArg(server.KeyPath)
	}

	target := func(login string) string {
		return login + "@" + shellArg(server.Host)
	}
	sshCmd := func(login string) string {
		if port == prepareDefaultSSHPort {
			return "ssh" + keyFlag + " " + target(login)
		}

		return fmt.Sprintf("ssh%s -p %d %s", keyFlag, port, target(login))
	}

	name := server.Name
	if name == "" {
		name = server.Host
	}

	return fmt.Sprintf(prepareRootGuideTemplate, user, sshCmd("root"), sshCmd(user), name)
}

var shellSafeArg = regexp.MustCompile(`^[A-Za-z0-9@%_+=:,./-]+$`)

// shellArg quotes arg for a POSIX shell only when it needs it, so ordinary hosts
// and paths stay readable. A leading "~/" stays unquoted so the shell still
// expands it to the home directory.
func shellArg(arg string) string {
	if strings.HasPrefix(arg, "~/") {
		rest := arg[2:]
		if rest == "" || shellSafeArg.MatchString(rest) {
			return arg
		}

		return "~/" + shellQuote(rest)
	}

	if arg != "" && shellSafeArg.MatchString(arg) {
		return arg
	}

	return shellQuote(arg)
}
