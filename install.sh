#!/bin/sh
# Installs qrt, or updates it when run again.
# In a copy of the source code it builds the app, elsewhere it downloads it.
set -e
repo=vojtata89-cell/qrt
bin="$HOME/.local/bin"

case "$(uname -s)" in
Linux) ;;
*) echo "qrt runs on Linux for now, Windows is planned." >&2; exit 1 ;;
esac

dir=$(dirname "$0")
mkdir -p "$bin"
if [ -f "$dir/main.go" ] && [ -f "$dir/internal/ui/app.go" ]; then
	cd "$dir"
	if ! command -v go >/dev/null; then
		echo "Go is missing. Install it from https://go.dev/dl or with your package manager and run this again." >&2
		exit 1
	fi
	go build -o qrt.new .
	mv qrt.new qrt
	ln -sf "$PWD/qrt" "$bin/qrt"
else
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) echo "There is no ready build for $(uname -m). Get the source code and run ./install.sh in it." >&2; exit 1 ;;
	esac
	from="${QRT_URL:-https://github.com/$repo/releases/latest/download}"
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	get() {
		if command -v curl >/dev/null; then
			curl -fsSL "$from/$1" -o "$tmp/$1"
		else
			wget -qO "$tmp/$1" "$from/$1"
		fi
	}
	echo "Downloading qrt for $arch"
	get "qrt-linux-$arch"
	get SHA256SUMS
	(cd "$tmp" && grep " qrt-linux-$arch\$" SHA256SUMS | sha256sum -c - >/dev/null) || {
		echo "The downloaded file is damaged, nothing was installed." >&2
		exit 1
	}
	chmod +x "$tmp/qrt-linux-$arch"
	# next to the old one first, so that a running qrt is not disturbed
	cp "$tmp/qrt-linux-$arch" "$bin/qrt.new"
	mv "$bin/qrt.new" "$bin/qrt"
fi

echo "Done, start it with: qrt"
case ":$PATH:" in
*":$bin:"*) ;;
*) echo "Add ~/.local/bin to your PATH first: export PATH=\"\$HOME/.local/bin:\$PATH\"" ;;
esac
command -v git >/dev/null || echo "git is missing, qrt needs it for every project."
command -v claude >/dev/null || echo "Claude Code (claude) is missing. Without it only Neon and Helium work: /team neon helium"
command -v agy >/dev/null || echo "The Antigravity CLI (agy) is missing. Without it only Opus and Sonnet work: /team opus sonnet"
