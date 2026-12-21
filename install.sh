#!/bin/sh
# Builds qrt and makes the command qrt available. Run it again to update.
set -e
cd "$(dirname "$0")"
if ! command -v go >/dev/null; then
	echo "Go is missing. Install it from https://go.dev/dl or with your package manager and run this again." >&2
	exit 1
fi
go build -o qrt.new .
mv qrt.new qrt
mkdir -p "$HOME/.local/bin"
ln -sf "$PWD/qrt" "$HOME/.local/bin/qrt"
echo "Done, start it with: qrt"
case ":$PATH:" in
*":$HOME/.local/bin:"*) ;;
*) echo "Add ~/.local/bin to your PATH first: export PATH=\"\$HOME/.local/bin:\$PATH\"" ;;
esac
command -v git >/dev/null || echo "git is missing, qrt needs it for every project."
command -v claude >/dev/null || echo "Claude Code (claude) is missing. Without it only Neon and Helium work: /team neon helium"
command -v agy >/dev/null || echo "The Antigravity CLI (agy) is missing. Without it only Opus and Sonnet work: /team opus sonnet"
