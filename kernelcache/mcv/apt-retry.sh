#!/bin/sh
# Update the package lists and run apt-get with the given arguments. If one fails, try both again.
#
# The servers of a mirror can be hours apart. The list from one server then names files that another
# does not have (404), or does not match the index. apt-get itself retries only dropped connections.
set -eu

# The same servers answer first for about a minute, so the last tries are further apart.
for pause in 5 10 20 40 60 60; do
    apt-get update && apt-get "$@" && exit
    echo "apt-retry: trying again in $pause seconds" >&2
    sleep "$pause"
    # apt-get keeps a list that is newer than the server's, and a server that is behind fails again.
    rm -rf /var/lib/apt/lists
done
apt-get update && apt-get "$@"
