#!/bin/sh
# Exercise scripts/install.sh against a local release server in a throwaway
# HOME: install location, PATH edits, version pinning, and fail-closed
# checksum handling.
set -eu

script_dir=$(cd "$(dirname "$0")" && pwd)
installer="$script_dir/install.sh"
tmp_parent=${TMPDIR:-/tmp}
tmp_dir=$(mktemp -d "$tmp_parent/qbitctl-install-test.XXXXXX")
server_pid=

cleanup() {
	if [ -n "$server_pid" ]; then
		kill "$server_pid" 2>/dev/null || true
		wait "$server_pid" 2>/dev/null || true
	fi
	rm -rf "$tmp_dir"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fail() {
	echo "install test: $*" >&2
	exit 1
}

if [ "$(id -u)" = 0 ]; then
	fail "run as a regular user; root always installs to the system directory"
fi

expected_line='curl -fsSL https://raw.githubusercontent.com/naterator/qbitctl/main/scripts/install.sh | bash'
grep -qxF "$expected_line" "$script_dir/../README.md" ||
	fail "README does not show the one-line install command"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
machine=$(uname -m)
case "$os:$machine" in
	darwin:x86_64|darwin:amd64) asset=qbitctl-darwin-amd64 ;;
	darwin:arm64|darwin:aarch64) asset=qbitctl-darwin-arm64 ;;
	linux:x86_64|linux:amd64) asset=qbitctl-linux-amd64 ;;
	linux:arm64|linux:aarch64) asset=qbitctl-linux-arm64 ;;
	*) fail "unsupported test platform: $os/$machine" ;;
esac

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	else
		shasum -a 256 "$1" | awk '{print $1}'
	fi
}

checksum_for() {
	printf '%s  %s\n' "$(sha256 "$1/$2")" "$2" > "$1/$2.sha256"
}

# Publish a raw asset with its checksum.
publish_named() {
	release_dir=$1
	name=$2
	content=$3
	mkdir -p "$release_dir"
	printf '%s\n' "$content" > "$release_dir/$name"
	checksum_for "$release_dir" "$name"
}

# Publish the raw asset, plus the compressed copies a release provides when
# "compressed" is given: .gz always, and .xz on Linux when xz is available.
publish() {
	release_dir=$1
	content=$2
	publish_named "$release_dir" "$asset" "$content"
	[ "${3:-}" = compressed ] || return 0
	gzip -9 -n -c "$release_dir/$asset" > "$release_dir/$asset.gz"
	checksum_for "$release_dir" "$asset.gz"
	if [ "$os" = linux ] && command -v xz >/dev/null 2>&1; then
		xz -c "$release_dir/$asset" > "$release_dir/$asset.xz"
		checksum_for "$release_dir" "$asset.xz"
	fi
}

server="$tmp_dir/server"
publish "$server/latest/download" "latest fixture" compressed
# Releases before compressed assets publish only the raw binary.
publish "$server/download/1.2.3" "pinned fixture"
# Include raw assets for every platform mapping in the installer matrix. The
# compressed fixtures above exercise format selection on the host platform,
# while these entries exercise OS and architecture detection independently.
for matrix_asset in \
	qbitctl-darwin-arm64 \
	qbitctl-darwin-amd64 \
	qbitctl-linux-amd64 \
	qbitctl-linux-arm64 \
	qbitctl-linux-arm \
	qbitctl-freebsd-amd64 \
	qbitctl-openbsd-arm64 \
	qbitctl-dragonfly-amd64; do
	matrix_content="$matrix_asset fixture"
	[ "$matrix_asset" = "$asset" ] && matrix_content="latest fixture"
	publish_named "$server/latest/download" "$matrix_asset" "$matrix_content"
done

port=$(python3 -c '
import socket

with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
')
python3 -m http.server "$port" --bind 127.0.0.1 --directory "$server" >/dev/null 2>&1 &
server_pid=$!
attempt=0
until curl --fail --silent "http://127.0.0.1:$port/latest/download/$asset" >/dev/null 2>&1; do
	attempt=$((attempt + 1))
	[ "$attempt" -lt 50 ] || fail "local HTTP server did not become ready"
	sleep 0.1
done
releases="http://127.0.0.1:$port"

# Run the installer as a user would: piped into bash, with a clean HOME,
# a minimal PATH, and a missing stand-in for /usr/local/bin.
run_installer() {
	home=$1
	shift
	mkdir -p "$home"
	env -i HOME="$home" PATH="/usr/bin:/bin:/usr/sbin:/sbin" TMPDIR="$tmp_dir" \
		QBITCTL_RELEASES_URL="$releases" QBITCTL_SYSTEM_BIN_DIR="$tmp_dir/no-system-bin" \
		"$@" bash < "$installer"
}

run_platform_installer() {
	platform_os=$1
	platform_machine=$2
	platform_asset=$3
	platform_content="$platform_asset fixture"
	[ "$platform_asset" = "$asset" ] && platform_content="latest fixture"
	platform_home="$tmp_dir/home-$platform_asset"
	platform_dir="$tmp_dir/bin-$platform_asset"
	platform_shim="$tmp_dir/shim-$platform_asset"
	mkdir -p "$platform_shim" "$platform_home"
	cat > "$platform_shim/uname" <<EOF
#!/bin/sh
case "\${1:-}" in
  -s) printf '%s\\n' '$platform_os' ;;
  -m) printf '%s\\n' '$platform_machine' ;;
  *) exit 1 ;;
esac
EOF
	chmod 0755 "$platform_shim/uname"
	if env -i HOME="$platform_home" PATH="$platform_shim:/usr/bin:/bin:/usr/sbin:/sbin" TMPDIR="$tmp_dir" \
		SHELL=/bin/zsh QBITCTL_RELEASES_URL="$releases" QBITCTL_INSTALL_DIR="$platform_dir" \
		QBITCTL_NO_MODIFY_PATH=1 bash < "$installer" > "$tmp_dir/platform.out" 2>&1; then
		assert_installed "$platform_dir/qbitctl" "$platform_content"
	else
		cat "$tmp_dir/platform.out"
		fail "installer rejected supported platform $platform_os/$platform_machine"
	fi
}

assert_installed() {
	target=$1
	content=$2
	[ -x "$target" ] || fail "$target was not installed as an executable"
	[ "$(cat "$target")" = "$content" ] || fail "$target does not contain the $content"
}

# 1. Default per-user install for zsh, with an idempotent PATH edit.
home="$tmp_dir/home-zsh"
run_installer "$home" SHELL=/bin/zsh > "$tmp_dir/out" 2>&1 || { cat "$tmp_dir/out"; fail "zsh install failed"; }
assert_installed "$home/.local/bin/qbitctl" "latest fixture"
# shellcheck disable=SC2016 # Match the literal $HOME line the installer writes.
grep -qxF 'export PATH="$HOME/.local/bin:$PATH"' "$home/.zshrc" || fail ".zshrc does not add ~/.local/bin to PATH"
run_installer "$home" SHELL=/bin/zsh > "$tmp_dir/out" 2>&1 || fail "zsh reinstall failed"
[ "$(grep -c '# Added by the qbitctl installer' "$home/.zshrc")" = 1 ] || fail "reinstall duplicated the PATH edit"

# 2. bash uses .bash_profile on macOS and .bashrc elsewhere.
home="$tmp_dir/home-bash"
run_installer "$home" SHELL=/bin/bash > "$tmp_dir/out" 2>&1 || fail "bash install failed"
bash_file="$home/.bashrc"
[ "$os" = darwin ] && bash_file="$home/.bash_profile"
grep -qF '.local/bin' "$bash_file" || fail "$bash_file does not add ~/.local/bin to PATH"

# 3. fish gets a conf.d snippet.
home="$tmp_dir/home-fish"
run_installer "$home" SHELL=/usr/bin/fish > "$tmp_dir/out" 2>&1 || fail "fish install failed"
# shellcheck disable=SC2016 # Match the literal $HOME line the installer writes.
grep -qxF 'fish_add_path -g "$HOME/.local/bin"' "$home/.config/fish/conf.d/qbitctl.fish" ||
	fail "fish conf.d snippet is missing"

# 4. QBITCTL_NO_MODIFY_PATH leaves startup files alone.
home="$tmp_dir/home-nopath"
run_installer "$home" SHELL=/bin/zsh QBITCTL_NO_MODIFY_PATH=1 > "$tmp_dir/out" 2>&1 || fail "no-path install failed"
[ ! -e "$home/.zshrc" ] || fail "QBITCTL_NO_MODIFY_PATH still edited .zshrc"
grep -qF 'is not on PATH' "$tmp_dir/out" || fail "installer did not explain the PATH step"

# 5. A writable system directory is used without touching startup files.
home="$tmp_dir/home-system"
system_bin="$tmp_dir/system-bin"
mkdir -p "$system_bin"
mkdir -p "$home"
env -i HOME="$home" PATH="$system_bin:/usr/bin:/bin" TMPDIR="$tmp_dir" SHELL=/bin/zsh \
	QBITCTL_RELEASES_URL="$releases" QBITCTL_SYSTEM_BIN_DIR="$system_bin" \
	bash < "$installer" > "$tmp_dir/out" 2>&1 || fail "system-directory install failed"
assert_installed "$system_bin/qbitctl" "latest fixture"
[ ! -e "$home/.zshrc" ] || fail "system-directory install edited .zshrc"

# 6. QBITCTL_VERSION and QBITCTL_INSTALL_DIR select a pinned release and location.
home="$tmp_dir/home-pinned"
custom="$tmp_dir/custom bin"
run_installer "$home" SHELL=/bin/zsh QBITCTL_VERSION=1.2.3 QBITCTL_INSTALL_DIR="$custom" QBITCTL_NO_MODIFY_PATH=1 \
	> "$tmp_dir/out" 2>&1 || { cat "$tmp_dir/out"; fail "pinned install failed"; }
assert_installed "$custom/qbitctl" "pinned fixture"
# The last download attempt must be the raw binary: the 1.2.3 fixture has no
# compressed assets, so any compressed attempt has to fall through.
grep -F "downloading" "$tmp_dir/out" | tail -1 | grep -qxF "qbitctl-install: downloading $asset" ||
	fail "an older release without compressed assets did not fall back to the raw binary"
if run_installer "$home" QBITCTL_VERSION='../../etc' > "$tmp_dir/out" 2>&1; then
	fail "installer accepted a malformed QBITCTL_VERSION"
fi

# 7. Checksum failures are fail-closed and leave the existing binary alone.
home="$tmp_dir/home-zsh"
target="$home/.local/bin/qbitctl"
cp "$target" "$tmp_dir/verified"
latest="$server/latest/download"
gz="$asset.gz"
good_sum=$(cat "$latest/$gz.sha256")

printf '%064d  %s\n' 0 "$gz" > "$latest/$gz.sha256"
if run_installer "$home" SHELL=/bin/zsh QBITCTL_DOWNLOAD_FORMAT=gz > "$tmp_dir/out" 2>&1; then
	fail "installer accepted a checksum mismatch"
fi
cmp -s "$tmp_dir/verified" "$target" || fail "a checksum mismatch replaced the installed binary"

printf '%s\n%064d  extra\n' "$good_sum" 0 > "$latest/$gz.sha256"
if run_installer "$home" SHELL=/bin/zsh QBITCTL_DOWNLOAD_FORMAT=gz > "$tmp_dir/out" 2>&1; then
	fail "installer accepted extra checksum records"
fi
cmp -s "$tmp_dir/verified" "$target" || fail "extra checksum records replaced the installed binary"

mv "$latest/$gz.sha256" "$tmp_dir/gz.sha256"
if run_installer "$home" SHELL=/bin/zsh QBITCTL_DOWNLOAD_FORMAT=gz > "$tmp_dir/out" 2>&1; then
	fail "installer succeeded without a checksum file"
fi
cmp -s "$tmp_dir/verified" "$target" || fail "a missing checksum replaced the installed binary"
mv "$tmp_dir/gz.sha256" "$latest/$gz.sha256"

# 7b. Some curl versions report success without creating the output file for a
# missing asset. A missing compressed asset must still fall back to the raw
# binary after its download is verified, and a missing checksum file must fail.
real_curl=$(command -v curl)
curl_shim="$tmp_dir/curl-shim"
mkdir -p "$curl_shim"
write_fake_curl() {
	cat > "$curl_shim/curl" <<EOF
#!/bin/sh
for arg in "\$@"; do
	case "\$arg" in
		"$1") exit 0 ;;
	esac
done
exec "$real_curl" "\$@"
EOF
	chmod 0755 "$curl_shim/curl"
}
curl_path="$curl_shim:/usr/bin:/bin:/usr/sbin:/sbin"
missing_format=$gz
[ -e "$latest/$asset.xz" ] && missing_format="$asset.xz"
mv "$latest/$missing_format" "$tmp_dir/primary-compressed"
other_format=
if [ "$missing_format" != "$gz" ]; then
	other_format=$gz
	mv "$latest/$gz" "$tmp_dir/other-compressed"
fi
write_fake_curl "http://127.0.0.1:$port/latest/download/$missing_format"
if ! run_installer "$home" SHELL=/bin/zsh PATH="$curl_path" QBITCTL_NO_MODIFY_PATH=1 \
	> "$tmp_dir/out" 2>&1; then
	cat "$tmp_dir/out"
	fail "installer did not fall back to the raw binary when curl succeeded without writing $missing_format"
fi
assert_installed "$target" "latest fixture"
grep -qF "$missing_format is not available; trying the next format" "$tmp_dir/out" ||
	fail "installer did not report the missing compressed asset $missing_format"
grep -F "downloading" "$tmp_dir/out" | tail -1 | grep -qxF "qbitctl-install: downloading $asset" ||
	fail "curl success without $missing_format did not fall through to the raw binary"
mv "$tmp_dir/primary-compressed" "$latest/$missing_format"
[ -z "$other_format" ] || mv "$tmp_dir/other-compressed" "$latest/$other_format"

write_fake_curl "http://127.0.0.1:$port/latest/download/$gz.sha256"
mv "$latest/$gz.sha256" "$tmp_dir/gz.sha256"
if run_installer "$home" SHELL=/bin/zsh PATH="$curl_path" QBITCTL_NO_MODIFY_PATH=1 QBITCTL_DOWNLOAD_FORMAT=gz \
	> "$tmp_dir/out" 2>&1; then
	fail "installer accepted a checksum download that returned success without a file"
fi
cmp -s "$tmp_dir/verified" "$target" || fail "a checksum download without a file replaced the installed binary"
mv "$tmp_dir/gz.sha256" "$latest/$gz.sha256"

# A corrupt archive whose checksum matches is rejected when it fails to unpack.
cp "$latest/$gz" "$tmp_dir/good.gz"
printf 'not gzip data\n' > "$latest/$gz"
checksum_for "$latest" "$gz"
if run_installer "$home" SHELL=/bin/zsh QBITCTL_DOWNLOAD_FORMAT=gz > "$tmp_dir/out" 2>&1; then
	fail "installer accepted an archive that does not decompress"
fi
grep -qF "could not decompress" "$tmp_dir/out" || fail "installer did not report the decompression failure"
cmp -s "$tmp_dir/verified" "$target" || fail "a corrupt archive replaced the installed binary"
cp "$tmp_dir/good.gz" "$latest/$gz"
checksum_for "$latest" "$gz"

# 8. Format selection: the smallest available format by default, or a forced one.
home="$tmp_dir/home-formats"
run_installer "$home" SHELL=/bin/zsh QBITCTL_NO_MODIFY_PATH=1 > "$tmp_dir/out" 2>&1 || fail "default-format install failed"
assert_installed "$home/.local/bin/qbitctl" "latest fixture"
expected=$gz
if [ "$os" = linux ] && [ -e "$latest/$asset.xz" ] && env -i PATH="/usr/bin:/bin:/usr/sbin:/sbin" sh -c 'command -v xz' >/dev/null; then
	expected="$asset.xz"
fi
grep -qxF "qbitctl-install: downloading $expected" "$tmp_dir/out" || fail "default install did not download $expected"
for format in raw gz; do
	run_installer "$home" SHELL=/bin/zsh QBITCTL_NO_MODIFY_PATH=1 QBITCTL_DOWNLOAD_FORMAT=$format \
		> "$tmp_dir/out" 2>&1 || fail "QBITCTL_DOWNLOAD_FORMAT=$format install failed"
	assert_installed "$home/.local/bin/qbitctl" "latest fixture"
done
if [ -e "$latest/$asset.xz" ]; then
	run_installer "$home" SHELL=/bin/zsh QBITCTL_NO_MODIFY_PATH=1 QBITCTL_DOWNLOAD_FORMAT=xz \
		> "$tmp_dir/out" 2>&1 || fail "QBITCTL_DOWNLOAD_FORMAT=xz install failed"
	assert_installed "$home/.local/bin/qbitctl" "latest fixture"
fi
if run_installer "$home" QBITCTL_DOWNLOAD_FORMAT=bz2 > "$tmp_dir/out" 2>&1; then
	fail "installer accepted an unknown QBITCTL_DOWNLOAD_FORMAT"
fi
grep -qF "must be xz, gz, or raw" "$tmp_dir/out" || fail "installer did not explain the invalid format"

# 9. Platform detection uses the documented release asset names, independent
# of the host running this test. Compressed assets are absent for these
# fixtures, so each supported mapping must fall through to its raw binary.
run_platform_installer Darwin arm64 qbitctl-darwin-arm64
run_platform_installer Darwin x86_64 qbitctl-darwin-amd64
run_platform_installer Linux x86_64 qbitctl-linux-amd64
run_platform_installer Linux aarch64 qbitctl-linux-arm64
run_platform_installer Linux armv7l qbitctl-linux-arm
run_platform_installer FreeBSD amd64 qbitctl-freebsd-amd64
run_platform_installer OpenBSD arm64 qbitctl-openbsd-arm64
run_platform_installer DragonFly x86_64 qbitctl-dragonfly-amd64

run_unsupported_platform() {
	platform_os=$1
	platform_machine=$2
	platform_shim="$tmp_dir/unsupported-shim-$platform_os-$platform_machine"
	mkdir -p "$platform_shim"
	cat > "$platform_shim/uname" <<EOF
#!/bin/sh
case "\${1:-}" in
  -s) printf '%s\\n' '$platform_os' ;;
  -m) printf '%s\\n' '$platform_machine' ;;
  *) exit 1 ;;
esac
EOF
	chmod 0755 "$platform_shim/uname"
	if env -i HOME="$tmp_dir/unsupported-home" PATH="$platform_shim:/usr/bin:/bin:/usr/sbin:/sbin" TMPDIR="$tmp_dir" \
		SHELL=/bin/zsh QBITCTL_RELEASES_URL="$releases" QBITCTL_INSTALL_DIR="$tmp_dir/unsupported-bin" \
		QBITCTL_NO_MODIFY_PATH=1 bash < "$installer" > "$tmp_dir/out" 2>&1; then
		fail "installer accepted unsupported platform $platform_os/$platform_machine"
	fi
	grep -qF "Download a release asset" "$tmp_dir/out" ||
		fail "unsupported platform $platform_os/$platform_machine did not point to release assets"
}

run_unsupported_platform Linux armv6l
run_unsupported_platform NetBSD evbarm
run_unsupported_platform SunOS i86pc
run_unsupported_platform MINGW64_NT-10.0 x86_64

# The script deliberately requires bash because it uses arrays, [[ ]], and
# pipefail. A direct /bin/sh invocation exits with a clear diagnostic before
# reaching any bash-only syntax.
if ! sh -c 'test -n "${BASH_VERSION:-}"'; then
	if sh "$installer" > "$tmp_dir/out" 2>&1; then
		fail "installer unexpectedly ran under sh"
	fi
	grep -qF "must be run with bash" "$tmp_dir/out" || fail "sh invocation lacked the bash diagnostic"
fi
if command -v dash >/dev/null 2>&1 && dash "$installer" > "$tmp_dir/out" 2>&1; then
	fail "installer unexpectedly ran under dash"
fi
if command -v dash >/dev/null 2>&1; then
	grep -qF "must be run with bash" "$tmp_dir/out" || fail "dash invocation lacked the bash diagnostic"
fi

echo "installer tests passed"
