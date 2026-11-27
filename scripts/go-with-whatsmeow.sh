#!/bin/sh
set -eu

# Timed polls use PollCreationMessageV6. The pinned whatsmeow version
# otherwise labels them as text and omits the poll creation metadata.
go mod download go.mau.fi/whatsmeow
module_dir=$(go list -m -f '{{.Dir}}' go.mau.fi/whatsmeow)
work_dir=$(mktemp -d)
trap 'rm -rf "$work_dir"' EXIT
cp -R "$module_dir" "$work_dir/whatsmeow"
chmod -R u+w "$work_dir/whatsmeow"

sed 's/case msg.PollCreationMessage != nil, msg.PollUpdateMessage != nil:/case msg.PollCreationMessage != nil, msg.PollCreationMessageV6 != nil, msg.PollUpdateMessage != nil:/' \
    "$module_dir/send.go" > "$work_dir/whatsmeow/send.go"
if cmp -s "$module_dir/send.go" "$work_dir/whatsmeow/send.go"; then
    echo "The whatsmeow poll transport changed. Check V6 classification before removing this patch." >&2
    exit 1
fi

cp go.mod "$work_dir/assistant.mod"
cp go.sum "$work_dir/assistant.sum"
go mod edit -modfile="$work_dir/assistant.mod" -replace="go.mau.fi/whatsmeow=$work_dir/whatsmeow"

subcommand=$1
shift
go "$subcommand" -modfile="$work_dir/assistant.mod" "$@"
