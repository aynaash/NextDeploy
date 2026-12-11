#!/bin/sh
# This script is retired. It installed nextdeployd by hand and started
# `nextdeployd serve`, a command that does not exist, so the service it
# wrote crash-looped. `nextdeploy prepare` installs the daemon with the
# verified binary, the hardened systemd unit and the server setup it needs.
#
# Kept as a stub so old links fail loudly instead of piping a 404 page
# into a shell.
cat >&2 <<'MSG'
daemon.sh is retired.

Install the NextDeploy daemon from your own machine instead:

  curl -sSf https://nextdeploy.org/install.sh | sh   # the CLI
  nextdeploy prepare                                 # sets up the server and installs nextdeployd

Docs: https://nextdeploy.org/docs
MSG
exit 1
