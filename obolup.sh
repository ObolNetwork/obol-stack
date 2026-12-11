#!/usr/bin/env bash

set -euo pipefail

# obolup.sh - Bootstrap installer for Obol Stack
# Usage: curl -sSL https://raw.githubusercontent.com/ObolNetwork/obol-stack/main/obolup.sh | bash

# Obol brand colors (24-bit true color — blog.obol.org/branding)
# Degrades gracefully: modern terminals render exact hex, older ones approximate.
OBOL_GREEN='\033[38;2;47;228;171m'     # #2FE4AB — primary brand green
OBOL_DARK_GREEN='\033[38;2;15;124;118m' # #0F7C76 — dark green (success)
OBOL_CYAN='\033[38;2;60;210;221m'      # #3CD2DD — info / cyan
OBOL_PURPLE='\033[38;2;145;103;228m'   # #9167E4 — accent purple
OBOL_AMBER='\033[38;2;250;186;90m'     # #FABA5A — warning amber
OBOL_RED='\033[38;2;221;96;60m'        # #DD603C — error red-orange
OBOL_MUTED='\033[38;2;102;122;128m'    # #667A80 — dim / muted gray
BOLD='\033[1m'
NC='\033[0m' # No Color

# Development mode detection
if [[ "${OBOL_DEVELOPMENT:-false}" == "true" ]]; then
	# Get script directory for development mode
	# Use -f to check for a real file, not /dev/fd/* from process substitution
	if [[ -n "${BASH_SOURCE[0]:-}" && -f "${BASH_SOURCE[0]}" ]]; then
		SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
	else
		# Fallback to current directory for curl | bash or bash <(...) cases
		SCRIPT_DIR="$(pwd)"
	fi
	WORKSPACE_DIR="$SCRIPT_DIR/.workspace"

	# Override directories to use local .workspace
	OBOL_CONFIG_DIR="${OBOL_CONFIG_DIR:-$WORKSPACE_DIR/config}"
	OBOL_DATA_DIR="${OBOL_DATA_DIR:-$WORKSPACE_DIR/data}"
	OBOL_STATE_DIR="${OBOL_STATE_DIR:-$WORKSPACE_DIR/state}"
	OBOL_BIN_DIR="${OBOL_BIN_DIR:-$WORKSPACE_DIR/bin}"

	log_warn() { echo -e "  ${OBOL_AMBER}${BOLD}!${NC} $1"; }
	log_warn "Development mode enabled - using local .workspace directory"
else
	# XDG Base Directory specification
	# https://specifications.freedesktop.org/basedir-spec/basedir-spec-latest.html
	XDG_CONFIG_HOME="${XDG_CONFIG_HOME:-$HOME/.config}"
	XDG_DATA_HOME="${XDG_DATA_HOME:-$HOME/.local/share}"
	XDG_STATE_HOME="${XDG_STATE_HOME:-$HOME/.local/state}"
	XDG_BIN_HOME="${XDG_BIN_HOME:-$HOME/.local/bin}"

	# Configuration directories with XDG defaults
	OBOL_CONFIG_DIR="${OBOL_CONFIG_DIR:-$XDG_CONFIG_HOME/obol}"
	OBOL_DATA_DIR="${OBOL_DATA_DIR:-$XDG_DATA_HOME/obol}"
	OBOL_STATE_DIR="${OBOL_STATE_DIR:-$XDG_STATE_HOME/obol}"
	OBOL_BIN_DIR="${OBOL_BIN_DIR:-$XDG_BIN_HOME}"
fi

# Pinned host tool versions.
# obolup.sh does not download these tools itself: after the obol binary is
# installed, `obol upgrade --tools-only` installs them from
# internal/tools/manifest.yaml, which pins the same versions together with a
# per-platform sha256 (verification fails closed). The values here are kept
# for Renovate and for the summary printed before installation;
# TestManifestMatchesObolup keeps them equal to manifest.yaml, so a version
# bump here must be paired with the manifest version AND sha256 update.
# renovate: datasource=github-releases depName=kubernetes/kubernetes
readonly KUBECTL_VERSION="1.37.4"
# renovate: datasource=github-releases depName=helm/helm
readonly HELM_VERSION="4.3.3"
# renovate: datasource=github-releases depName=k3d-io/k3d
readonly K3D_VERSION="5.9.0"
# renovate: datasource=github-releases depName=helmfile/helmfile
readonly HELMFILE_VERSION="1.9.0"
# renovate: datasource=github-releases depName=derailed/k9s
readonly K9S_VERSION="0.60.0"
# renovate: datasource=github-releases depName=databus23/helm-diff
readonly HELM_DIFF_VERSION="3.15.16"
# Ollama is the exception: obolup.sh installs it itself (install_ollama),
# from the GitHub release, verified against these sha256 values. Renovate
# bumps OLLAMA_VERSION only; TestObolupOllamaPins fails until
# OLLAMA_SHA256_VERSION and every sha256 below are updated from the release's
# sha256sum.txt (https://github.com/ollama/ollama/releases/download/v<V>/sha256sum.txt).
# renovate: datasource=github-releases depName=ollama/ollama
readonly OLLAMA_VERSION="0.40.22"
readonly OLLAMA_SHA256_VERSION="0.40.19"
readonly OLLAMA_SHA256_LINUX_AMD64="8eb99f9dd91c82f4c51a2c891415bfbdf07bd43f627d82514c47dfd613d2070f"
readonly OLLAMA_SHA256_LINUX_ARM64="29e1dd8826628d73c49655b497c70cb3f3c40f7d0d43ca8f8a150a4e6e4dbc72"
readonly OLLAMA_SHA256_LINUX_AMD64_ROCM="a0441f39adf2c4da3e9513ee8f24e088fdcbc6236eef715e5db0fc2c5ba59985"
readonly OLLAMA_SHA256_DARWIN="86ece905ada3d389e182426a77ac7dc4311c654ce578810be1a7fdfa9b9a3ef0"

# Repository URL for building from source
readonly OBOL_REPO_URL="git@github.com:ObolNetwork/obol-stack.git"

# Logging functions — matching the Go CLI's ui package output style.
# Info/Error are top-level (no indent), Success/Warn are subordinate (2-space indent).
log_info() {
	echo -e "${OBOL_GREEN}${BOLD}==>${NC} $1"
}

log_success() {
	echo -e "  ${OBOL_GREEN}${BOLD}✓${NC} $1"
}

log_warn() {
	echo -e "  ${OBOL_AMBER}${BOLD}!${NC} $1"
}

log_error() {
	echo -e "${OBOL_RED}${BOLD}✗${NC} $1"
}

# Print dimmed secondary text (matches Go CLI's u.Dim)
log_dim() {
	echo -e "${OBOL_MUTED}$1${NC}"
}

# Non-interactive install mode — set OBOL_ASSUME_YES=1 (or pass --yes/-y) to
# accept every prompt. Useful for CI, remote installs, and `curl | sh` runs
# where /dev/tty is unavailable.
ASSUME_YES=false
if [[ "${OBOL_ASSUME_YES:-}" == "1" || "${OBOL_ASSUME_YES:-}" == "true" ]]; then
	ASSUME_YES=true
fi
for arg in "$@"; do
	case "$arg" in
	--yes | -y) ASSUME_YES=true ;;
	esac
done
readonly ASSUME_YES

# OBOL_NONINTERACTIVE=true never prompts: every question takes its safe
# default (no for anything that installs extra software or starts/stops
# services) and the installer prints the command to run later instead. The
# same applies automatically when no terminal is available (CI, pipes without
# a controlling terminal). --yes still accepts prompts explicitly.
NONINTERACTIVE=false
if [[ "${OBOL_NONINTERACTIVE:-}" == "1" || "${OBOL_NONINTERACTIVE:-}" == "true" ]]; then
	NONINTERACTIVE=true
fi
readonly NONINTERACTIVE

# Check if command exists
command_exists() {
	command -v "$1" >/dev/null 2>&1
}

# can_prompt succeeds when the user can be asked a question. Prompts read from
# /dev/tty rather than stdin, because under `curl ... | bash` stdin is the
# script itself. `[[ -c /dev/tty ]]` only checks the device node exists; in
# containers and some CI runners it exists but cannot be opened (no
# controlling terminal), so also check that it actually opens.
can_prompt() {
	[[ "$NONINTERACTIVE" != "true" ]] || return 1
	[[ -c /dev/tty ]] || return 1
	{ true </dev/tty; } 2>/dev/null
}

# prompt_read <var> <prompt> <default>
# The only place obolup.sh reads user input. Stores the answer (or <default>
# when the user just presses enter, input ends, or prompting is impossible)
# in the variable named <var>. Never blocks without a terminal.
prompt_read() {
	local __var="$1" __prompt="$2" __default="$3" __reply=""
	if can_prompt; then
		if ! read -r -p "$__prompt" __reply </dev/tty 2>/dev/tty; then
			__reply=""
		fi
	fi
	if [[ -z "$__reply" ]]; then
		__reply="$__default"
	fi
	printf -v "$__var" '%s' "$__reply"
}

# confirm <question> <default y|n>
# Returns 0 for yes. --yes answers yes; without a terminal (or with
# OBOL_NONINTERACTIVE=true) the default is used, so callers must pass "n" for
# anything that installs extra software or starts/stops services.
confirm() {
	local question="$1" default="$2" hint="[y/N]" answer=""
	if [[ "$default" == "y" ]]; then
		hint="[Y/n]"
	fi
	if [[ "$ASSUME_YES" == "true" ]]; then
		log_info "$question — yes (--yes)"
		return 0
	fi
	if ! can_prompt; then
		return 1
	fi
	prompt_read answer "  $question $hint: " "$default"
	[[ "$answer" == [Yy]* ]]
}

# sudo_available succeeds when a sudo command can run without hanging:
# either credentials are cached / NOPASSWD (`sudo -n true`), or a terminal is
# available for the password prompt. Without a terminal, sudo would fail or
# wait for a password nobody can type, so callers skip the step and print
# the command for the user to run instead.
sudo_available() {
	if [[ "$(id -u)" == "0" ]]; then
		return 0
	fi
	command_exists sudo || return 1
	if sudo -n true 2>/dev/null; then
		return 0
	fi
	can_prompt
}

# sudo_cmd runs a command as root (directly when already root).
sudo_cmd() {
	if [[ "$(id -u)" == "0" ]]; then
		"$@"
	else
		sudo "$@"
	fi
}

# run_obol runs the installed obol binary against the directories this script
# installed into (they may come from XDG defaults or the dev .workspace and
# are not necessarily exported).
run_obol() {
	env OBOL_CONFIG_DIR="$OBOL_CONFIG_DIR" \
		OBOL_DATA_DIR="$OBOL_DATA_DIR" \
		OBOL_STATE_DIR="$OBOL_STATE_DIR" \
		OBOL_BIN_DIR="$OBOL_BIN_DIR" \
		"$OBOL_BIN_DIR/obol" "$@"
}

# Check host prerequisites that the installer cannot provide itself.
# Binaries we download (helm, kubectl, k3d, etc.) are not checked here —
# only tools the user must install separately.
check_prerequisites() {
	local missing=()

	if [[ ${#missing[@]} -gt 0 ]]; then
		log_error "Missing prerequisites:"
		echo ""
		for dep in "${missing[@]}"; do
			echo "  • $dep"
		done
		echo ""
		log_dim "  Install the above, then re-run obolup.sh"
		echo ""
		return 1
	fi

	return 0
}

# Detect installation mode (install vs upgrade)
detect_installation_mode() {
	if [[ -f "$OBOL_BIN_DIR/obol" ]]; then
		echo "upgrade"
	else
		echo "install"
	fi
}

docker_info_check() {
	local seconds="${1:-15}"
	local output_file="${2:-${TMPDIR:-/tmp}/obol-docker-info.log}"

	rm -f "$output_file"
	docker info >"$output_file" 2>&1 &
	local pid=$!
	for _ in $(seq 1 "$seconds"); do
		if ! kill -0 "$pid" 2>/dev/null; then
			if wait "$pid"; then
				return 0
			else
				local rc=$?
				return "$rc"
			fi
		fi
		sleep 1
	done

	kill "$pid" >/dev/null 2>&1 || true
	wait "$pid" >/dev/null 2>&1 || true
	return 124
}

# Check Docker installation and availability
check_docker() {
	log_info "Checking Docker requirements..."

	# Check if docker command exists
	if ! command_exists docker; then
		log_error "Docker is not installed"
		echo ""
		echo "  Obol Stack requires Docker to run k3d clusters."
		echo ""
		echo "  Install Docker:"
		echo "    • Ubuntu/Debian: https://docs.docker.com/engine/install/ubuntu/"
		echo "    • macOS: https://docs.docker.com/desktop/install/mac-install/"
		echo "    • Other: https://docs.docker.com/engine/install/"
		echo ""
		return 1
	fi

	# Check if Docker daemon is running and accessible
	local docker_check_log="${TMPDIR:-/tmp}/obol-docker-info.$$"
	if ! docker_info_check 15 "$docker_check_log"; then
		# Distinguish permission errors from daemon-not-running
		local docker_err
		docker_err=$(cat "$docker_check_log" 2>/dev/null || true)

		if echo "$docker_err" | grep -qi "permission denied"; then
			log_error "Docker is installed but your user does not have permission to access it"
			echo ""
			echo "  Add your user to the docker group and apply the change:"
			echo "    sudo usermod -aG docker \$USER"
			echo "    newgrp docker"
			echo ""
			log_dim "  Then run this installer again."
			echo ""
			return 1
		fi

		if [[ "$(uname -s)" == "Linux" ]]; then
			# Starting the daemon needs root. Only try when sudo cannot
			# hang (cached credentials, NOPASSWD, or a terminal for the
			# password prompt); otherwise fall through to the instructions.
			if sudo_available; then
				log_warn "Docker daemon is not running — attempting to start..."
				# Try systemd first (apt/yum installs), then snap
				if command_exists systemctl && systemctl list-unit-files docker.service >/dev/null 2>&1; then
					sudo_cmd systemctl start docker 2>/dev/null && sleep 2
				elif command_exists snap && snap list docker >/dev/null 2>&1; then
					sudo_cmd snap start docker 2>/dev/null && sleep 3
				fi
			else
				log_warn "Docker daemon is not running and sudo needs a password, which cannot be entered without a terminal"
			fi
		elif [[ "$(uname -s)" == "Darwin" ]]; then
			# Start Docker Desktop if it's installed but not running
			if [[ -d "/Applications/Docker.app" ]]; then
				log_warn "Docker Desktop is not running — starting it now..."
				if ! open -a Docker; then
					log_warn "Could not open Docker Desktop"
				fi
				# Docker Desktop can take a while to initialise; poll until ready
				local wait_secs=0
				while ! docker_info_check 10 "$docker_check_log"; do
					if [[ $wait_secs -ge 60 ]]; then
						break
					fi
					sleep 2
					wait_secs=$((wait_secs + 2))
				done
			fi
		fi

		# Re-check after start attempt
		if ! docker_info_check 15 "$docker_check_log"; then
			log_error "Docker daemon is not running"
			echo ""
			echo "  Please start the Docker daemon:"
			if [[ "$(uname -s)" == "Linux" ]]; then
				echo "    • systemd:  sudo systemctl start docker"
				echo "    • snap:     sudo snap start docker"
			else
				echo "    • macOS/Windows: Start Docker Desktop application"
				echo "    • If macOS says Docker is damaged, move /Applications/Docker.app to Trash"
				echo "      and reinstall Docker Desktop from https://www.docker.com/products/docker-desktop/"
			fi
			echo ""
			log_dim "  Then run this installer again."
			echo ""
			return 1
		fi
		log_success "Docker daemon started"
	fi

	# Check Docker version (require at least 20.10.0 for k3d compatibility)
	local docker_version
	docker_version=$(docker version --format '{{.Server.Version}}' 2>/dev/null || echo "0.0.0")

	# Extract major.minor version
	local major minor
	major=$(echo "$docker_version" | cut -d. -f1)
	minor=$(echo "$docker_version" | cut -d. -f2)

	if [[ "$major" -lt 20 ]] || { [[ "$major" -eq 20 ]] && [[ "$minor" -lt 10 ]]; }; then
		log_warn "Docker version $docker_version is older than recommended (20.10.0+)"
		log_warn "k3d may not work correctly with older Docker versions"
	fi

	# Check Docker networking (ensure bridge network works)
	if ! docker network ls >/dev/null 2>&1; then
		log_error "Docker networking is not functional"
		echo ""
		echo "Docker networking is required for k3d clusters."
		echo "Please check your Docker installation."
		echo ""
		return 1
	fi

	log_success "Docker is installed and running (version $docker_version)"
	return 0
}

# Create directory structure
create_directories() {
	log_info "Creating directory structure..."

	# Config directories
	mkdir -p "$OBOL_BIN_DIR"
	mkdir -p "$OBOL_CONFIG_DIR"
	mkdir -p "$OBOL_DATA_DIR"
	mkdir -p "$OBOL_STATE_DIR"

	log_success "Directories created"
}

# Get version information
get_version_info() {
	local version="0.0.0" # Default semantic version
	local git_commit="unknown"
	local build_time
	local git_dirty="false"

	# Get build timestamp (YYYYMMDDHHMMSS format)
	build_time=$(date -u +"%Y%m%d%H%M%S")

	# Get git information if available
	if command_exists git && [[ -d .git ]]; then
		# Get short commit hash
		git_commit=$(git rev-parse --short HEAD 2>/dev/null || echo "unknown")

		# Check if repo is dirty (has uncommitted changes)
		if ! git diff --quiet 2>/dev/null || ! git diff --cached --quiet 2>/dev/null; then
			git_dirty="true"
		fi

		# Try to get version from git tag
		local git_tag
		git_tag=$(git describe --tags --exact-match 2>/dev/null || echo "")
		if [[ -n "$git_tag" ]]; then
			# Strip 'v' prefix if present
			version="${git_tag#v}"
		fi
	fi

	echo "$version" "$git_commit" "$build_time" "$git_dirty"
}

# Install obol binary for development mode (wrapper script)
install_dev_wrapper() {
	log_info "Installing development wrapper script..."

	# Get script directory
	if [[ -n "${BASH_SOURCE[0]:-}" ]]; then
		SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
	else
		SCRIPT_DIR="$(pwd)"
	fi

	local tmp_obol="$OBOL_BIN_DIR/obol.tmp"

	# Create wrapper script that uses 'go run'
	cat >"$tmp_obol" <<'EOF'
#!/usr/bin/env bash
# Obol CLI Development Wrapper
# This script runs the obol CLI using 'go run' for rapid development

# Find the project root (where obolup.sh is located)
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

# Run the CLI
cd "$SCRIPT_DIR" && exec go run -a ./cmd/obol "$@"
EOF

	chmod +x "$tmp_obol"
	mv "$tmp_obol" "$OBOL_BIN_DIR/obol"
	log_success "Installed development wrapper at $OBOL_BIN_DIR/obol"
}

# Compute the SHA256 hash of a file.
# Portable: macOS ships shasum, Linux ships sha256sum.
sha256_file() {
	local file="$1"
	if command_exists sha256sum; then
		sha256sum "$file" | awk '{print $1}'
	elif command_exists shasum; then
		shasum -a 256 "$file" | awk '{print $1}'
	else
		return 1
	fi
}

# Download a URL to a file with retries (3 attempts, short sleep between).
# Used for the obol release binary and its SHA256SUMS file only.
download_with_retries() {
	local url="$1"
	local dest="$2"
	local attempts=3
	local attempt

	for attempt in $(seq 1 "$attempts"); do
		if command_exists curl; then
			if curl -fsSL "$url" -o "$dest"; then
				return 0
			fi
		elif command_exists wget; then
			if wget -q "$url" -O "$dest"; then
				return 0
			fi
		else
			log_error "Neither curl nor wget is available"
			return 1
		fi

		if [[ "$attempt" -lt "$attempts" ]]; then
			log_warn "Download failed (attempt $attempt/$attempts), retrying in 2s..."
			sleep 2
		fi
	done

	rm -f "$dest"
	return 1
}

# Verify a downloaded release binary against the published SHA256SUMS file.
# Fails closed: returns 2 on a *verified* checksum mismatch (tamper — the caller
# must abort hard and NOT fall back to a source build), and returns 1 on a
# missing checksum entry or no local sha256 tool. If SHA256SUMS itself can't be
# fetched, also fails closed unless OBOL_ALLOW_UNVERIFIED=1 is explicitly set,
# in which case the install proceeds unverified (return 0).
verify_release_checksum() {
	local release_tag="$1"
	local binary_name="$2"
	local binary_path="$3"

	local sums_url="https://github.com/ObolNetwork/obol-stack/releases/download/${release_tag}/SHA256SUMS"
	local tmp_sums="${binary_path}.sha256sums"

	if ! download_with_retries "$sums_url" "$tmp_sums"; then
		if [[ "${OBOL_ALLOW_UNVERIFIED:-}" == "1" || "${OBOL_ALLOW_UNVERIFIED:-}" == "true" ]]; then
			log_warn "SHA256SUMS not published for $release_tag, skipping checksum verification (OBOL_ALLOW_UNVERIFIED set)"
			return 0
		fi
		log_error "Could not fetch SHA256SUMS for $release_tag, refusing to install an unverified binary"
		echo ""
		echo "  Set OBOL_ALLOW_UNVERIFIED=1 to bypass this check if you understand the risk."
		echo ""
		return 1
	fi

	# Match on the artifact name as published (e.g. obol_darwin_arm64),
	# handling both "hash  name" and "hash *name" (binary mode) formats.
	local expected_hash
	expected_hash=$(awk -v name="$binary_name" '$2 == name || $2 == "*"name {print $1; exit}' "$tmp_sums")
	rm -f "$tmp_sums"

	if [[ -z "$expected_hash" ]]; then
		log_error "No checksum entry for $binary_name in SHA256SUMS ($release_tag), refusing to install an unverified binary"
		return 1
	fi

	local actual_hash
	if ! actual_hash=$(sha256_file "$binary_path"); then
		log_error "Neither sha256sum nor shasum is available, refusing to install an unverified binary"
		return 1
	fi

	if [[ "$actual_hash" != "$expected_hash" ]]; then
		log_error "Checksum mismatch for $binary_name ($release_tag)"
		echo ""
		echo "  Expected: $expected_hash"
		echo "  Actual:   $actual_hash"
		echo ""
		echo "The downloaded binary may be corrupted or tampered with."
		echo "Please re-run the installer. If the problem persists, report an issue at:"
		echo "  https://github.com/ObolNetwork/obol-stack/issues"
		echo ""
		# Exit code 2 signals a *verified* mismatch (as opposed to the
		# generic 1 used above for "couldn't verify at all") so callers can
		# tell tamper apart from unavailability and refuse to silently fall
		# back to another download over the same (possibly compromised)
		# channel.
		return 2
	fi

	log_success "Checksum verified for $binary_name"
	return 0
}

# Download and install binary from GitHub releases
download_release() {
	local release_tag="$1"
	log_info "Downloading release: $release_tag"

	# Detect OS and architecture
	local os arch
	case "$(uname -s)" in
	Linux*) os="linux" ;;
	Darwin*) os="darwin" ;;
	*)
		log_error "Unsupported OS: $(uname -s)"
		return 1
		;;
	esac

	case "$(uname -m)" in
	x86_64) arch="amd64" ;;
	aarch64 | arm64) arch="arm64" ;;
	*)
		log_error "Unsupported architecture: $(uname -m)"
		return 1
		;;
	esac

	# Construct download URL
	local binary_name="obol_${os}_${arch}"
	local download_url="https://github.com/ObolNetwork/obol-stack/releases/download/${release_tag}/${binary_name}"

	log_info "Downloading from: $download_url"

	local tmp_obol="$OBOL_BIN_DIR/obol.tmp"

	# Download binary (with retries)
	if ! download_with_retries "$download_url" "$tmp_obol"; then
		log_warn "Failed to download release $release_tag"
		rm -f "$tmp_obol"
		return 1
	fi

	# Verify against the published SHA256SUMS before installing. Propagate
	# a verified-tamper (exit 2) distinctly from a generic verification
	# failure (exit 1) so the caller knows falling back to another download
	# method is unsafe.
	local verify_status=0
	verify_release_checksum "$release_tag" "$binary_name" "$tmp_obol" || verify_status=$?
	if [[ "$verify_status" -ne 0 ]]; then
		rm -f "$tmp_obol"
		return "$verify_status"
	fi

	chmod +x "$tmp_obol"
	mv "$tmp_obol" "$OBOL_BIN_DIR/obol"
	log_success "Downloaded and installed release $release_tag"
	return 0
}

# Build from source (latest or specific commit)
build_from_source() {
	local build_ref="${1:-main}"
	log_info "Building from source (ref: $build_ref)..."

	# Create temporary directory
	local tmp_dir
	tmp_dir=$(mktemp -d)
	trap "rm -rf '$tmp_dir'" EXIT

	# TODO Perhaps git and golang need to be installed in tmp dir in order to build from source

	log_info "Cloning repository..."
	if ! git clone --depth 1 --branch "$build_ref" "$OBOL_REPO_URL" "$tmp_dir" 2>/dev/null; then
		# If branch doesn't exist, try as a tag
		if ! git clone "$OBOL_REPO_URL" "$tmp_dir" 2>/dev/null; then
			log_error "Failed to clone repository"
			return 1
		fi
		cd "$tmp_dir"
		git checkout "$build_ref" 2>/dev/null || {
			log_error "Failed to checkout ref: $build_ref"
			return 1
		}
	fi

	cd "$tmp_dir"

	# Get version information
	read -r version git_commit build_time git_dirty <<<"$(get_version_info)"

	# Build binary
	log_info "Building binary..."
	local ldflags="-X github.com/ObolNetwork/obol-stack/internal/version.Version=$version"
	ldflags="$ldflags -X github.com/ObolNetwork/obol-stack/internal/version.GitCommit=$git_commit"
	ldflags="$ldflags -X github.com/ObolNetwork/obol-stack/internal/version.BuildTime=$build_time"
	ldflags="$ldflags -X github.com/ObolNetwork/obol-stack/internal/version.GitDirty=$git_dirty"

	local tmp_obol="$OBOL_BIN_DIR/obol.tmp"

	if ! go build -ldflags "$ldflags" -o "$tmp_obol" ./cmd/obol; then
		log_error "Failed to build binary"
		rm -f "$tmp_obol"
		return 1
	fi

	chmod +x "$tmp_obol"
	mv "$tmp_obol" "$OBOL_BIN_DIR/obol"
	log_success "Built and installed from source"
	return 0
}

# Install obol binary
install_obol_binary() {
	# Get current version if exists (for upgrade messaging)
	local current_version=""
	if [[ -f "$OBOL_BIN_DIR/obol" ]]; then
		current_version=$("$OBOL_BIN_DIR/obol" version 2>/dev/null | head -1 || echo "")
	fi

	log_info "Installing obol binary..."

	# Development mode: install wrapper script
	if [[ "${OBOL_DEVELOPMENT:-false}" == "true" ]]; then
		install_dev_wrapper
		return 0
	fi

	# Production mode: handle OBOL_RELEASE
	local release="${OBOL_RELEASE:-latest}"

	if [[ "$release" == "latest" ]]; then
		log_info "OBOL_RELEASE=latest: attempting to download latest release..."

		# Try to get latest release tag from GitHub API
		local latest_tag=""
		if command_exists curl; then
			# macOS-compatible: use sed instead of grep -oP
			# Disable errexit temporarily to handle curl failure gracefully
			set +e
			latest_tag=$(curl -fsSL https://api.github.com/repos/ObolNetwork/obol-stack/releases/latest 2>/dev/null | sed -n 's/.*"tag_name": "\([^"]*\)".*/\1/p')
			set -e
		fi

		# If we got a tag, try to download it
		if [[ -n "$latest_tag" ]]; then
			local dl_status=0
			download_release "$latest_tag" || dl_status=$?
			if [[ "$dl_status" -eq 0 ]]; then
				show_version_change "$current_version"
				return 0
			fi
			if [[ "$dl_status" -eq 2 ]]; then
				# Verified tamper (checksum mismatch), not mere
				# unavailability: building from source would just re-fetch
				# over the same, possibly compromised, channel. Abort hard
				# instead of silently "recovering" into an unverified install.
				log_error "Checksum verification failed for $latest_tag — refusing to fall back to building from source over the same network channel."
				return 1
			fi
			log_warn "Download failed, falling back to building from source..."
		else
			log_info "No releases found, building from source..."
		fi

		# Fallback: build from source
		build_from_source "main"
		show_version_change "$current_version"
	else
		# Specific release requested
		log_info "Attempting to download release: $release"
		local dl_status=0
		download_release "$release" || dl_status=$?
		if [[ "$dl_status" -eq 0 ]]; then
			show_version_change "$current_version"
			return 0
		fi
		if [[ "$dl_status" -eq 2 ]]; then
			log_error "Checksum verification failed for $release — refusing to fall back to building from source over the same network channel."
			return 1
		fi

		log_warn "Release $release not found or download failed, building from source..."
		build_from_source "$release"
		show_version_change "$current_version"
	fi
}

# Show version change after upgrade
show_version_change() {
	local old_version="$1"

	# Get new version
	local new_version=""
	if [[ -f "$OBOL_BIN_DIR/obol" ]]; then
		new_version=$("$OBOL_BIN_DIR/obol" version 2>/dev/null | head -1 || echo "")
	fi

	# Show upgrade message if versions are different
	if [[ -n "$old_version" && -n "$new_version" ]]; then
		if [[ "$old_version" != "$new_version" ]]; then
			echo ""
			log_success "Upgraded: $old_version → $new_version"
		else
			echo ""
			log_success "Already at version: $new_version"
		fi
	elif [[ -n "$new_version" ]]; then
		echo ""
		log_success "Installed version: $new_version"
	fi
}

# Copy bootstrap script to bin directory for easy upgrades
copy_bootstrap_script() {
	# Skip in development mode
	if [[ "${OBOL_DEVELOPMENT:-false}" == "true" ]]; then
		log_info "Development mode: skipping bootstrap script copy"
		return 0
	fi

	# Skip if we're already running from OBOL_BIN_DIR (avoid self-copy loop)
	local script_path=""
	if [[ -n "${BASH_SOURCE[0]:-}" ]]; then
		script_path="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
		if [[ "$script_path" == "$OBOL_BIN_DIR/"* ]]; then
			log_info "Already running from OBOL_BIN_DIR, skipping self-copy"
			return 0
		fi
	fi

	# Check if running from stdin (piped from curl) vs from a file
	local script_source_url="https://raw.githubusercontent.com/ObolNetwork/obol-stack/main/obolup.sh"

	if [[ -z "${BASH_SOURCE[0]:-}" ]] || [[ ! -f "${BASH_SOURCE[0]}" ]]; then
		# Running from stdin (curl | bash) - download the script
		log_info "Downloading bootstrap script to $OBOL_BIN_DIR/obolup.sh..."

		if curl -fsSL "$script_source_url" -o "$OBOL_BIN_DIR/obolup.sh"; then
			chmod +x "$OBOL_BIN_DIR/obolup.sh"
			log_success "Bootstrap script installed at $OBOL_BIN_DIR/obolup.sh"
			log_info "To upgrade in future, run: obolup.sh"
		else
			log_warn "Failed to download bootstrap script (non-critical)"
			log_info "You can manually download it later with:"
			echo ""
			echo "  curl -fsSL $script_source_url -o $OBOL_BIN_DIR/obolup.sh"
			echo "  chmod +x $OBOL_BIN_DIR/obolup.sh"
			echo ""
		fi
	else
		# Running from a file - copy it
		log_info "Copying bootstrap script to $OBOL_BIN_DIR/obolup.sh..."

		if cp "${BASH_SOURCE[0]}" "$OBOL_BIN_DIR/obolup.sh"; then
			chmod +x "$OBOL_BIN_DIR/obolup.sh"
			log_success "Bootstrap script installed at $OBOL_BIN_DIR/obolup.sh"
			log_info "To upgrade in future, run: obolup.sh"
		else
			log_warn "Failed to copy bootstrap script (non-critical)"
		fi
	fi
}

# Compare semantic versions (returns 0 if v1 >= v2, 1 otherwise)
version_ge() {
	local v1="$1"
	local v2="$2"

	# Remove 'v' prefix if present
	v1="${v1#v}"
	v2="${v2#v}"

	# Simple version comparison using sort -V
	if printf '%s\n%s\n' "$v2" "$v1" | sort -V -C 2>/dev/null; then
		return 0
	else
		return 1
	fi
}


# Install the pinned host tools (kubectl, helm, k3d, helmfile, k9s and the
# helm-diff plugin) through the obol CLI. `obol upgrade --tools-only`
# downloads the versions pinned in internal/tools/manifest.yaml, verifies each
# download against its sha256 (fail closed) and installs it atomically into
# the obol bin dir. Compatible copies already on $PATH (or set via
# OBOL_<TOOL>) are used as they are and never modified.
install_tools() {
	log_info "Installing pinned tools..."
	log_dim "  kubectl v$KUBECTL_VERSION, helm v$HELM_VERSION, k3d v$K3D_VERSION, helmfile v$HELMFILE_VERSION, k9s v$K9S_VERSION, helm-diff v$HELM_DIFF_VERSION (sha256-verified)"

	if [[ ! -x "$OBOL_BIN_DIR/obol" ]]; then
		log_warn "obol binary not found in $OBOL_BIN_DIR, cannot install tools"
		return 1
	fi

	if [[ "${OBOL_DEVELOPMENT:-false}" == "true" ]]; then
		log_dim "  Development mode: the first obol invocation compiles the CLI with 'go run', this can take a while"
	fi

	if run_obol upgrade --tools-only; then
		return 0
	fi

	log_warn "Tool installation did not complete (continuing...)"
	echo ""
	echo "  Retry later with:"
	echo "    obol upgrade --tools-only"
	echo ""
	log_dim "  'obol stack init' and 'obol stack up' also install missing required tools."
	echo ""
	return 1
}

# --- Ollama -----------------------------------------------------------------
#
# Ollama (https://github.com/ollama/ollama, MIT licence) is the optional host
# runtime for local models. Thanks to the Ollama authors: this follows their
# release layout and their Linux installer's conventions (an `ollama` system
# user with its home in /usr/share/ollama, a systemd service running
# `ollama serve`). It is written from scratch; no code is copied from Ollama's
# install.sh. Unlike that script, obolup.sh:
#   - downloads the pinned release asset from GitHub and verifies its sha256
#     (OLLAMA_SHA256_*) before extracting anything;
#   - swaps the new install into place only once it is complete, so a failed
#     download or extraction leaves the previous Ollama working;
#   - never installs GPU drivers, adds package repositories or touches kernel
#     modules: it only reports what it finds;
#   - writes a sandboxed systemd unit, only when there is none or it is ours,
#     and restarts Ollama only when the binary or the unit changed;
#   - binds Ollama to the Docker bridge (docker0) address, which k3d pods
#     reach, instead of every interface. Not a firewall: a host on the same
#     network segment that routes 172.17.0.1 via this machine can still
#     connect unless the INPUT policy drops it (obol doctor prints a rule);
#   - leaves the invoking user's groups and PATH alone.

# Install prefix (bin/ollama and lib/ollama, the release tarball's layout),
# the systemd unit and the marker that makes the unit ours. The OBOL_OLLAMA_*
# overrides exist for tests.
OLLAMA_PREFIX="${OBOL_OLLAMA_PREFIX:-/usr/local}"
OLLAMA_UNIT_FILE="${OBOL_OLLAMA_UNIT_FILE:-/etc/systemd/system/ollama.service}"
readonly OLLAMA_UNIT_MARKER="# Managed by obolup.sh (obol-stack)."
readonly OLLAMA_STAMP=".obolup-install"
readonly OLLAMA_GPU_GUIDE="https://docs.ollama.com/gpu"

# Set by install_ollama_linux / ollama_choose_bind.
OLLAMA_CONSENTED=false
OLLAMA_WANT_ROCM=false
OLLAMA_NVIDIA_OK=false
OLLAMA_BIND=""
# Set by ollama_configure_shell_env when the ollama CLI needs an
# OLLAMA_HOST line that obolup.sh did not add (for the end-of-run summary).
OLLAMA_ENV_LINE=""
OLLAMA_ENV_REASON=""
OLLAMA_ENV_SHOWN=false

# ollama_root runs one step of the Linux Ollama install as root.
# install_ollama_linux checks sudo_available before the first step; checking
# again here keeps a later step from hanging when the sudo credentials expired
# during the download. OBOLUP_OLLAMA_ROOT=direct runs the step as the current
# user (tests, against a temporary OBOL_OLLAMA_PREFIX).
ollama_root() {
	if [[ "${OBOLUP_OLLAMA_ROOT:-}" == "direct" ]]; then
		"$@"
		return
	fi
	if ! sudo_available; then
		log_error "sudo needs a password and there is no terminal to enter it"
		return 1
	fi
	sudo_cmd "$@"
}

# ollama_asset_sha256 <asset> prints the pinned sha256 of a release asset.
# Fails when the sha256 pins belong to another version (a version-only bump).
ollama_asset_sha256() {
	[[ "$OLLAMA_SHA256_VERSION" == "$OLLAMA_VERSION" ]] || return 1
	case "$1" in
	ollama-linux-amd64.tar.zst) echo "$OLLAMA_SHA256_LINUX_AMD64" ;;
	ollama-linux-arm64.tar.zst) echo "$OLLAMA_SHA256_LINUX_ARM64" ;;
	ollama-linux-amd64-rocm.tar.zst) echo "$OLLAMA_SHA256_LINUX_AMD64_ROCM" ;;
	Ollama-darwin.zip) echo "$OLLAMA_SHA256_DARWIN" ;;
	*) return 1 ;;
	esac
}

# ollama_cache_dir prints where downloads are kept until the install is done:
# a directory on the user's disk, not a tmpfs /tmp (the Linux bundle is
# ~1.5 GB, plus ~1 GB of ROCm libraries).
ollama_cache_dir() {
	if [[ "$(uname -s)" == "Darwin" ]]; then
		echo "$HOME/Library/Caches/obol/ollama"
	else
		echo "${XDG_CACHE_HOME:-$HOME/.cache}/obol/ollama"
	fi
}

# ollama_fetch_verified <asset> <dir>
# Downloads a release asset of the pinned Ollama version into <dir> and checks
# it against the pinned sha256. A verified copy from an earlier, interrupted
# run is reused. Returns 2 on a checksum mismatch (the file is deleted), 1 on
# any other failure.
ollama_fetch_verified() {
	local asset="$1" dir="$2" expected actual
	local url="https://github.com/ollama/ollama/releases/download/v${OLLAMA_VERSION}/${asset}"
	local dest="$dir/$asset"

	if ! expected=$(ollama_asset_sha256 "$asset"); then
		log_error "No pinned sha256 for $asset of Ollama v$OLLAMA_VERSION"
		return 1
	fi
	mkdir -p "$dir" || return 1

	if [[ -f "$dest" ]] && [[ "$(sha256_file "$dest" 2>/dev/null)" == "$expected" ]]; then
		log_success "Using the verified $asset downloaded earlier"
		return 0
	fi
	rm -f "$dest" "$dest.part"

	log_info "Downloading $url"
	local progress="--silent"
	if can_prompt; then
		progress="--progress-bar"
	fi
	if ! curl --fail --location --show-error "$progress" --retry 3 --retry-delay 2 -o "$dest.part" "$url"; then
		rm -f "$dest.part"
		log_error "Download of $asset failed"
		return 1
	fi

	if ! actual=$(sha256_file "$dest.part"); then
		rm -f "$dest.part"
		log_error "Neither sha256sum nor shasum is available, refusing to install an unverified Ollama"
		return 1
	fi
	if [[ "$actual" != "$expected" ]]; then
		rm -f "$dest.part"
		log_error "Checksum mismatch for $asset (Ollama v$OLLAMA_VERSION)"
		echo "  Expected: $expected"
		echo "  Actual:   $actual"
		echo "  Nothing was installed. Re-run obolup.sh; if it persists, report it at"
		echo "  https://github.com/ObolNetwork/obol-stack/issues"
		return 2
	fi

	mv -f "$dest.part" "$dest" || return 1
	log_success "Checksum verified for $asset"
	return 0
}

# ollama_version_of <ollama binary> prints the binary's own (client) version.
# `ollama --version` also asks the server, and prints "Warning: could not
# connect ... client version is X" when none answers on OLLAMA_HOST (which is
# the case for the CLI without OLLAMA_HOST once Ollama listens on docker0).
ollama_version_of() {
	local out ver
	out=$(OLLAMA_HOST=127.0.0.1:9 "$1" --version 2>&1 </dev/null || true)
	ver=$(sed -n 's/.*client version is \([0-9][0-9.]*\).*/\1/p' <<<"$out" | head -n1)
	if [[ -z "$ver" ]]; then
		ver=$(sed -n 's/.*ollama version is \([0-9][0-9.]*\).*/\1/p' <<<"$out" | head -n1)
	fi
	echo "$ver"
}

# ollama_stamp_field <field> prints a field of the stamp obolup.sh writes into
# lib/ollama (version=, bundles=), or nothing. Always succeeds: it runs in
# $(…) under set -euo pipefail, and a missing stamp (Ollama installed by
# its own installer) must not end the script.
ollama_stamp_field() {
	sed -n "s/^$1=//p" "$OLLAMA_PREFIX/lib/ollama/$OLLAMA_STAMP" 2>/dev/null | head -n1 || true
}

# ollama_gpu_report prints what GPU Ollama can use and sets OLLAMA_WANT_ROCM
# (fetch the ROCm libraries: only when the amdgpu kernel driver's /dev/kfd
# exists) and OLLAMA_NVIDIA_OK. It never installs anything.
# OBOLUP_SYS_ROOT prefixes /sys and /dev (tests).
ollama_gpu_report() {
	local root="${OBOLUP_SYS_ROOT:-}" arch="$1"
	local nvidia=false amd=false d vendor class

	for d in "$root"/sys/bus/pci/devices/*; do
		[[ -r "$d/vendor" && -r "$d/class" ]] || continue
		vendor=$(cat "$d/vendor" 2>/dev/null || true)
		class=$(cat "$d/class" 2>/dev/null || true)
		# PCI class 0x03xxxx: display controller.
		[[ "$class" == 0x03* ]] || continue
		case "$vendor" in
		0x10de) nvidia=true ;;
		0x1002) amd=true ;;
		esac
	done

	OLLAMA_WANT_ROCM=false
	OLLAMA_NVIDIA_OK=false
	if [[ -e "$root/dev/kfd" ]]; then
		if [[ "$arch" == "amd64" ]]; then
			OLLAMA_WANT_ROCM=true
			log_success "GPU: AMD GPU, ROCm kernel driver present: installing Ollama's ROCm libraries too"
		else
			log_warn "GPU: AMD GPU, but Ollama has no ROCm build for $arch: running on CPU"
		fi
		return 0
	fi

	if [[ "$nvidia" == "true" ]]; then
		if command_exists nvidia-smi && nvidia-smi -L >/dev/null 2>&1; then
			OLLAMA_NVIDIA_OK=true
			log_success "GPU: NVIDIA GPU, driver working"
		else
			log_warn "GPU: NVIDIA GPU, no driver: running on CPU (guide: $OLLAMA_GPU_GUIDE)"
			ollama_driver_hint
		fi
	elif [[ "$amd" == "true" ]]; then
		log_warn "GPU: AMD GPU, no ROCm kernel driver (/dev/kfd missing): running on CPU (guide: $OLLAMA_GPU_GUIDE)"
	elif [[ -f "$root/etc/nv_tegra_release" ]]; then
		log_warn "GPU: NVIDIA Jetson: obolup.sh does not install the JetPack libraries, running on CPU (guide: $OLLAMA_GPU_GUIDE)"
	else
		log_dim "  GPU: CPU only"
	fi
}

# ollama_driver_hint: Ollama's own install.sh installs NVIDIA's driver
# packages whenever it sees an NVIDIA card without a working driver, whether
# or not the card is supported. If they are on this host (and the driver
# still does not work), say how to check and remove them. Read-only: it never
# removes anything.
ollama_driver_hint() {
	local root="${OBOLUP_SYS_ROOT:-}" found=()

	if [[ -e "$root/usr/share/keyrings/cuda-archive-keyring.gpg" ]] ||
		compgen -G "$root/etc/apt/sources.list.d/cuda*" >/dev/null; then
		found+=("NVIDIA apt repository (cuda-keyring)")
	fi
	if command_exists dpkg-query &&
		[[ "$(dpkg-query -W -f='${Status}' cuda-drivers 2>/dev/null || true)" == "install ok installed" ]]; then
		found+=("cuda-drivers")
	fi
	if grep -qsrE '^[[:space:]]*blacklist[[:space:]]+nouveau' "$root/etc/modprobe.d" "$root/usr/lib/modprobe.d" "$root/lib/modprobe.d"; then
		found+=("nouveau blacklist")
	fi
	[[ ${#found[@]} -gt 0 ]] || return 0

	local IFS=","
	log_dim "  Found driver packages Ollama's installer may have added (${found[*]}). Check: dpkg -l cuda-keyring cuda-drivers 'nvidia-*'; remove: sudo apt-get purge cuda-drivers cuda-keyring && sudo apt-get autoremove --purge && sudo update-initramfs -u, then reboot"
}

# ollama_docker_bridge_ip prints the Docker default bridge gateway: what
# `docker network inspect bridge` reports (this follows a custom "bip"), else
# the docker0 interface address, else Docker's default 172.17.0.1. The stack's
# llm/ollama Endpoints resolve host-gateway, which is this same address.
ollama_docker_bridge_ip() {
	local ip=""
	if command_exists docker; then
		ip=$(docker network inspect bridge --format '{{range .IPAM.Config}}{{.Gateway}} {{end}}' 2>/dev/null |
			tr ' ' '\n' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$' | head -n1 || true)
	fi
	if [[ -z "$ip" ]] && command_exists ip; then
		ip=$(ip -4 -o addr show dev docker0 2>/dev/null | awk '{split($4, a, "/"); print a[1]; exit}' || true)
	fi
	echo "${ip:-172.17.0.1}"
}

# ollama_choose_bind sets OLLAMA_BIND to the address Ollama should listen on
# (port 11434), or to "" for Ollama's default (127.0.0.1) when the Docker
# bridge is not the way the cluster reaches the host.
ollama_choose_bind() {
	OLLAMA_BIND=""
	if [[ "${OBOL_BACKEND:-k3d}" == "k3s" ]]; then
		log_warn "k3s backend: pods reach the host on its primary address, not a Docker bridge,"
		echo "  so Ollama keeps listening on 127.0.0.1 and the cluster cannot reach it."
		echo "  To let it, add Environment=\"OLLAMA_HOST=<host address>:11434\" with 'sudo systemctl edit ollama'"
		echo "  (that address is usually reachable from your network too: firewall port 11434)."
		return 0
	fi

	local ip local_ips=""
	ip=$(ollama_docker_bridge_ip)
	if command_exists ip; then
		local_ips=$(ip -4 -o addr show 2>/dev/null | awk '{split($4, a, "/"); print a[1]}' || true)
	fi
	if [[ -n "$local_ips" ]] && ! grep -qxF "$ip" <<<"$local_ips"; then
		if command_exists docker && docker network inspect bridge >/dev/null 2>&1; then
			log_warn "Docker's bridge address $ip is not on this host (rootless or remote Docker?):"
			echo "  Ollama keeps listening on 127.0.0.1. Set OLLAMA_HOST for the ollama service yourself"
			echo "  ('sudo systemctl edit ollama') to an address the cluster can reach."
			return 0
		fi
		log_dim "  Docker's bridge ($ip) is not up yet: Ollama starts listening once Docker creates it"
	fi
	OLLAMA_BIND="$ip"
}

# ollama_unit_content <prefix> <bind> <home> <groups> <pre-start> [models]
# Prints the systemd unit obolup.sh installs. <bind> empty keeps Ollama's
# default (127.0.0.1); <groups> are existing GPU device groups (render,
# video); <pre-start> is an absolute nvidia-modprobe path or empty; [models]
# is an OLLAMA_MODELS directory set in a drop-in, outside <home>.
ollama_unit_content() {
	local prefix="$1" bind="$2" home="$3" groups="$4" prestart="$5" models="${6:-}"
	local protect_home="yes" rw="$home" p
	if [[ -n "$models" && "$models" != "$home" && "$models" != "$home"/* ]]; then
		rw="$home $models"
	fi
	# ProtectHome=yes hides /home, /root and /run/user entirely; keep a
	# directory there reachable (ReadWritePaths makes it writable) with
	# read-only instead.
	for p in $rw; do
		case "$p" in
		/home/* | /root | /root/* | /run/user/*) protect_home="read-only" ;;
		esac
	done

	cat <<EOF
$OLLAMA_UNIT_MARKER It rewrites this file when its template changes.
# Override settings with a drop-in ('sudo systemctl edit ollama'), or delete
# this line to keep your own edits. Models live in $home (the ollama user's
# home); if you move them (OLLAMA_MODELS), add a ReadWritePaths= for the new
# path in the same drop-in. Ollama: https://github.com/ollama/ollama (MIT).
[Unit]
Description=Ollama (installed by obolup.sh)
Documentation=https://docs.ollama.com
# Ollama listens on the Docker bridge address, which exists once Docker runs.
# Ordered after Docker but not tied to it (no Requires=/BindsTo=/Wants=): if
# Docker is absent or starts later, the bind fails and systemd retries every
# 5 seconds for as long as it takes (StartLimitIntervalSec=0).
After=network-online.target docker.service
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
ExecStart=$prefix/bin/ollama serve
User=ollama
Group=ollama
EOF
	if [[ -n "$groups" ]]; then
		echo "SupplementaryGroups=$groups"
	fi
	if [[ -n "$bind" ]]; then
		echo "Environment=\"OLLAMA_HOST=$bind:11434\""
	fi
	# Smaller KV cache: Hermes asks for >=64K context, and an 8-bit cache
	# (which needs flash attention) takes about half the memory of the f16
	# default, in RAM or VRAM. Parallel slots, loaded-model count and keep-alive
	# stay at Ollama's defaults: capping them would queue paid buyers behind
	# the operator. Override with 'sudo systemctl edit ollama'.
	cat <<'EOF'
Environment="OLLAMA_FLASH_ATTENTION=1"
Environment="OLLAMA_KV_CACHE_TYPE=q8_0"
EOF
	if [[ -n "$prestart" ]]; then
		# NoNewPrivileges stops the setuid nvidia-modprobe that the NVIDIA
		# libraries run to create /dev/nvidia-uvm after a cold boot, so do
		# it here, privileged ("+") and allowed to fail ("-").
		echo "ExecStartPre=-+$prestart -u -c=0"
	fi
	cat <<EOF
Restart=always
RestartSec=5
# Sandboxing. Devices stay visible (no PrivateDevices=/DeviceAllow=) for GPUs.
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=$rw
ProtectHome=$protect_home
PrivateTmp=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
RestrictRealtime=yes
RestrictNamespaces=yes
LockPersonality=yes
CapabilityBoundingSet=
AmbientCapabilities=
SystemCallArchitectures=native
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK

[Install]
WantedBy=multi-user.target
EOF
}

# ollama_dropin_content <bind>: the drop-in that sets the bind address when
# the unit is not ours (obol-host.conf is obolup.sh's own file name).
ollama_dropin_content() {
	cat <<EOF
$OLLAMA_UNIT_MARKER Ollama listens on the Docker bridge only.
[Service]
Environment="OLLAMA_HOST=$1:11434"
EOF
}

# ollama_write_root_file <path> <content>: writes a root-owned file
# atomically (temporary file, then rename).
ollama_write_root_file() {
	local path="$1" content="$2"
	ollama_root mkdir -p "$(dirname "$path")" &&
		printf '%s\n' "$content" | ollama_root tee "$path.obolup-new" >/dev/null &&
		ollama_root chmod 644 "$path.obolup-new" &&
		ollama_root mv -f "$path.obolup-new" "$path"
}

# ollama_may_change <question>: changes to an existing Ollama service need
# consent too. Given once (installing or upgrading counts), it covers the rest
# of the run; without a terminal only OBOL_INSTALL_OLLAMA=true gives it.
ollama_may_change() {
	if [[ "$OLLAMA_CONSENTED" == "true" ]]; then
		return 0
	fi
	case "${OBOL_INSTALL_OLLAMA:-}" in
	true | 1)
		OLLAMA_CONSENTED=true
		return 0
		;;
	esac
	if confirm "$1" "y"; then
		OLLAMA_CONSENTED=true
		return 0
	fi
	log_dim "  Not changed. To apply it later: OBOL_INSTALL_OLLAMA=true obolup.sh"
	return 1
}

# ollama_unit_kind prints none | ours | upstream (the unit Ollama's install.sh
# writes) | other.
ollama_unit_kind() {
	local unit="$1"
	if [[ ! -f "$unit" ]]; then
		echo "none"
	elif grep -qF "$OLLAMA_UNIT_MARKER" "$unit"; then
		echo "ours"
	elif grep -qx "Description=Ollama Service" "$unit" && grep -q '^ExecStart=.*/ollama serve$' "$unit" &&
		! grep '^Environment=' "$unit" | grep -qv '^Environment="PATH='; then
		# Ollama's install.sh template, with no settings added by hand (an
		# extra Environment= line, e.g. OLLAMA_MODELS, makes it "other").
		echo "upstream"
	else
		echo "other"
	fi
}

# ollama_configure_service <binary changed: true|false>
# Creates the ollama user, installs or updates the unit (or, for a unit that
# is not ours, the bind drop-in), and (re)starts Ollama when something
# changed.
ollama_configure_service() {
	local binary_changed="$1"
	local unit="$OLLAMA_UNIT_FILE"
	local dropin_dir="${unit}.d"
	local dropin="$dropin_dir/obol-host.conf"

	if ! command_exists systemctl || [[ ! -d /run/systemd/system ]]; then
		log_warn "No systemd: start Ollama yourself with:"
		echo "    ${OLLAMA_BIND:+OLLAMA_HOST=$OLLAMA_BIND:11434 }$OLLAMA_PREFIX/bin/ollama serve"
		return 0
	fi

	if ! id ollama >/dev/null 2>&1; then
		ollama_may_change "Create the 'ollama' system user for the service?" || return 0
		local nologin=/bin/false
		[[ -x /usr/sbin/nologin ]] && nologin=/usr/sbin/nologin
		log_info "Creating the 'ollama' system user (home /usr/share/ollama)"
		ollama_root useradd -r -s "$nologin" -U -m -d /usr/share/ollama ollama || return 1
	fi
	local home
	home=$(getent passwd ollama | cut -d: -f6)
	home="${home:-/usr/share/ollama}"
	# ReadWritePaths= must exist or the service fails to start (226/NAMESPACE).
	if [[ ! -d "$home" ]]; then
		ollama_root install -d -o ollama -g ollama -m 755 "$home" || return 1
	fi

	local groups="" g
	for g in render video; do
		if getent group "$g" >/dev/null 2>&1; then
			groups="${groups:+$groups }$g"
		fi
	done
	local prestart=""
	if [[ "$OLLAMA_NVIDIA_OK" == "true" ]] && command_exists nvidia-modprobe; then
		prestart=$(command -v nvidia-modprobe)
	fi

	# An OLLAMA_MODELS set in a drop-in must stay writable under the sandbox.
	local models=""
	models=$(cat "$dropin_dir"/*.conf 2>/dev/null | sed -n 's/.*OLLAMA_MODELS=\([^"[:space:]]*\).*/\1/p' | tail -n1 || true)

	local desired kind changed=false
	desired=$(ollama_unit_content "$OLLAMA_PREFIX" "$OLLAMA_BIND" "$home" "$groups" "$prestart" "$models")
	kind=$(ollama_unit_kind "$unit")

	if [[ "$kind" == "upstream" ]]; then
		echo ""
		log_info "$unit was written by Ollama's own installer"
		echo "  obolup.sh can replace it with its sandboxed unit (a copy is kept as"
		echo "  $unit.obolup-backup)."
		if ollama_may_change "Replace it?"; then
			ollama_root cp -p "$unit" "$unit.obolup-backup" || return 1
			kind="none"
		else
			log_dim "  Keeping it; obolup.sh only sets the bind address in a drop-in."
		fi
	fi

	case "$kind" in
	none | ours)
		if [[ "$(cat "$unit" 2>/dev/null || true)" != "$desired" ]]; then
			if [[ "$kind" == "ours" ]]; then
				log_info "obolup.sh's Ollama service unit changed${OLLAMA_BIND:+ (Ollama listens on $OLLAMA_BIND:11434)}"
			else
				log_info "Installing the ollama service${OLLAMA_BIND:+ (Ollama listens on $OLLAMA_BIND:11434)}"
			fi
			ollama_may_change "Write $unit and restart Ollama?" || return 0
			ollama_write_root_file "$unit" "$desired" || return 1
			log_success "Wrote $unit"
			changed=true
		fi
		# Older obolup.sh versions wrote OLLAMA_HOST=0.0.0.0 here; a drop-in
		# overrides the unit, so it goes (unless the bind could not move).
		if [[ -f "$dropin" && -n "$OLLAMA_BIND" ]]; then
			log_info "$dropin (from an older obolup.sh) makes Ollama listen on all interfaces"
			ollama_may_change "Remove it and restart Ollama?" || return 0
			ollama_root rm -f "$dropin" || return 1
			log_success "Removed $dropin (it made Ollama listen on all interfaces)"
			changed=true
		fi
		;;
	*)
		[[ "$kind" == "other" ]] && log_dim "  $unit is not obolup.sh's: leaving it as it is"
		if [[ -n "$OLLAMA_BIND" ]] && [[ "$(cat "$dropin" 2>/dev/null || true)" != "$(ollama_dropin_content "$OLLAMA_BIND")" ]]; then
			log_info "Ollama should listen on the Docker bridge only ($OLLAMA_BIND:11434)"
			ollama_may_change "Write $dropin and restart Ollama?" || return 0
			ollama_write_root_file "$dropin" "$(ollama_dropin_content "$OLLAMA_BIND")" || return 1
			log_success "Wrote $dropin (Ollama listens on $OLLAMA_BIND:11434)"
			changed=true
		fi
		;;
	esac

	if [[ -f "$dropin" && -z "$OLLAMA_BIND" ]] && grep -q 'OLLAMA_HOST=0.0.0.0' "$dropin"; then
		log_warn "$dropin makes Ollama listen on all interfaces (Ollama has no authentication)"
	fi
	local f
	for f in "$dropin_dir"/*.conf; do
		[[ -f "$f" && "$f" != "$dropin" ]] || continue
		if grep -q 'OLLAMA_HOST' "$f"; then
			log_warn "$f sets OLLAMA_HOST, which overrides obolup.sh's bind address"
		fi
	done

	# Nothing changed: leave the service exactly as it is (also when the
	# user stopped or disabled it).
	if [[ "$changed" != "true" && "$binary_changed" != "true" ]]; then
		if ! systemctl is-active --quiet ollama 2>/dev/null; then
			log_dim "  The ollama service is not running. Start it with: sudo systemctl enable --now ollama"
		fi
		return 0
	fi
	if [[ "$changed" == "true" ]]; then
		ollama_root systemctl daemon-reload || return 1
	fi
	if ! systemctl is-enabled --quiet ollama 2>/dev/null; then
		ollama_root systemctl enable ollama >/dev/null 2>&1 || log_warn "Could not enable the ollama service"
	fi
	log_info "Restarting the ollama service"
	ollama_root systemctl restart ollama || log_warn "Could not restart the ollama service: see 'systemctl status ollama'"
	return 0
}

# ollama_configure_shell_env: the ollama CLI talks to 127.0.0.1:11434 unless
# OLLAMA_HOST says otherwise, so with the server on the Docker bridge it
# needs OLLAMA_HOST. Offered for the shell profile like the PATH line
# (configure_path): on consent, with --yes, or with OBOL_MODIFY_PATH=yes.
# (`obol` finds the docker0 bind by itself.)
ollama_configure_shell_env() {
	[[ -n "$OLLAMA_BIND" ]] || return 0
	local line="export OLLAMA_HOST=$OLLAMA_BIND:11434"
	local profile
	profile=$(detect_shell_profile)

	if grep -qxF "$line" "$profile" 2>/dev/null; then
		log_success "OLLAMA_HOST already set in $profile"
		return 0
	fi
	echo ""
	log_info "The ollama CLI needs OLLAMA_HOST to reach the server on the Docker bridge:"
	echo ""
	echo "    $line"
	echo ""
	if grep -qE '^[[:space:]]*(export[[:space:]]+)?OLLAMA_HOST=' "$profile" 2>/dev/null; then
		log_warn "$profile already sets a different OLLAMA_HOST: change it to the line above"
		OLLAMA_ENV_LINE="$line"
		OLLAMA_ENV_REASON="$profile sets a different OLLAMA_HOST: change it to this line."
		return 0
	fi

	local add=false asked=false
	if [[ "$ASSUME_YES" == "true" ]] || can_prompt; then
		asked=true
		if confirm "Add it to $profile?" "y"; then
			add=true
		fi
	elif [[ "${OBOL_MODIFY_PATH:-no}" == "yes" ]]; then
		add=true
	fi
	if [[ "$add" != "true" ]]; then
		log_dim "  Add it to your shell profile ($profile) yourself, or run it in each shell."
		OLLAMA_ENV_LINE="$line"
		if [[ "$asked" == "true" ]]; then
			OLLAMA_ENV_REASON="Not added to $profile (you declined): add it there yourself, or run it in each shell."
		else
			OLLAMA_ENV_REASON="obolup.sh could not ask (no terminal), so it did not add it to $profile: add it there yourself (or re-run with OBOL_MODIFY_PATH=yes)."
		fi
		return 0
	fi
	{
		echo ""
		echo "# Added by Obol Stack installer: Ollama listens on the Docker bridge"
		echo "$line"
	} >>"$profile"
	log_success "Added OLLAMA_HOST to $profile (new shells; run the line above for this one)"
}

# print_ollama_env_reminder repeats, at the end of the run, the OLLAMA_HOST
# line a bare `ollama` command now needs, when obolup.sh moved Ollama to the
# Docker bridge but did not add the line to the shell profile.
print_ollama_env_reminder() {
	[[ -n "$OLLAMA_ENV_LINE" && "$OLLAMA_ENV_SHOWN" != "true" ]] || return 0
	OLLAMA_ENV_SHOWN=true
	[[ "${OLLAMA_HOST:-}" != "${OLLAMA_ENV_LINE#export OLLAMA_HOST=}" ]] || return 0
	echo ""
	log_warn "Ollama listens on the Docker bridge now, so a bare 'ollama' command (ollama list, ollama pull …) needs:"
	echo ""
	echo "    $OLLAMA_ENV_LINE"
	echo ""
	log_dim "  $OLLAMA_ENV_REASON"
	return 0
}

# ollama_free_mb <path>: free space (MiB) on the filesystem holding <path>
# or its nearest existing parent.
ollama_free_mb() {
	local p="$1"
	while [[ ! -e "$p" && "$p" != "/" ]]; do
		p=$(dirname "$p")
	done
	df -Pk "$p" 2>/dev/null | awk 'NR == 2 {print int($4 / 1024)}' || true
}

# ollama_preflight_linux <asset...>: everything the install needs, checked
# before asking for consent and before downloading anything.
ollama_preflight_linux() {
	local missing=() cache need_cache=1700 need_prefix=3000 free
	command_exists curl || missing+=("curl")
	command_exists tar || missing+=("tar")
	if ! command_exists sha256sum && ! command_exists shasum; then
		missing+=("sha256sum (coreutils)")
	fi
	if ! command_exists zstd; then
		log_error "Ollama's Linux release is a .tar.zst archive and zstd is not installed"
		echo "  Install zstd with your package manager, then re-run obolup.sh:"
		echo "    Debian/Ubuntu: sudo apt-get install zstd"
		echo "    Fedora/RHEL:   sudo dnf install zstd"
		echo "    Arch:          sudo pacman -S zstd"
		return 1
	fi
	if [[ ${#missing[@]} -gt 0 ]]; then
		log_error "Installing Ollama needs: ${missing[*]}"
		return 1
	fi
	if [[ "$(id -u)" != "0" ]] && [[ "${OBOLUP_OLLAMA_ROOT:-}" != "direct" ]] && ! sudo_available; then
		log_warn "Installing Ollama needs sudo, which would prompt for a password without a terminal"
		return 1
	fi
	if [[ "$OLLAMA_WANT_ROCM" == "true" ]]; then
		need_cache=$((need_cache + 1100))
		need_prefix=$((need_prefix + 2900))
	fi
	cache=$(ollama_cache_dir)
	free=$(ollama_free_mb "$cache")
	if [[ -n "$free" && "$free" -lt "$need_cache" ]]; then
		log_error "Not enough space for the download in $cache: ${free} MiB free, ${need_cache} MiB needed"
		return 1
	fi
	free=$(ollama_free_mb "$OLLAMA_PREFIX/lib")
	if [[ -n "$free" && "$free" -lt "$need_prefix" ]]; then
		log_error "Not enough space in $OLLAMA_PREFIX/lib: ${free} MiB free, ${need_prefix} MiB needed"
		return 1
	fi
	return 0
}

# ollama_swap_into_place <staging>: moves a complete extracted install
# (<staging>/bin/ollama, <staging>/lib/ollama) over the current one. The old
# lib/ollama is kept aside until the new binary is in place and restored if
# any step fails.
ollama_swap_into_place() {
	local staging="$1"
	local lib="$OLLAMA_PREFIX/lib/ollama" bin="$OLLAMA_PREFIX/bin/ollama"
	local old="$OLLAMA_PREFIX/lib/ollama.obolup-old" newbin="$OLLAMA_PREFIX/bin/.ollama.obolup-new"

	if [[ ! -x "$staging/bin/ollama" || ! -d "$staging/lib/ollama" ]]; then
		log_error "The extracted Ollama is incomplete; keeping the current install"
		return 1
	fi
	ollama_root install -d -m 755 "$OLLAMA_PREFIX/bin" || return 1
	ollama_root mv -f "$staging/bin/ollama" "$newbin" || return 1
	ollama_root rm -rf "$old" || return 1
	if [[ -e "$lib" ]]; then
		ollama_root mv "$lib" "$old" || return 1
	fi
	if ! ollama_root mv "$staging/lib/ollama" "$lib"; then
		[[ -e "$old" ]] && ollama_root mv "$old" "$lib"
		ollama_root rm -f "$newbin"
		return 1
	fi
	if ! ollama_root mv -f "$newbin" "$bin"; then
		ollama_root rm -rf "$lib"
		[[ -e "$old" ]] && ollama_root mv "$old" "$lib"
		ollama_root rm -f "$newbin"
		return 1
	fi
	ollama_root rm -rf "$old" "$staging"
	return 0
}

# ollama_install_linux_payload <arch>: download, verify, extract into a
# staging directory next to lib/ollama, check the new binary runs, swap.
ollama_install_linux_payload() {
	local arch="$1" cache asset assets status
	local staging="$OLLAMA_PREFIX/lib/ollama.obolup-new"
	local lib="$OLLAMA_PREFIX/lib/ollama" old="$OLLAMA_PREFIX/lib/ollama.obolup-old"

	assets=("ollama-linux-${arch}.tar.zst")
	if [[ "$OLLAMA_WANT_ROCM" == "true" ]]; then
		assets+=("ollama-linux-${arch}-rocm.tar.zst")
	fi

	cache=$(ollama_cache_dir)
	for asset in "${assets[@]}"; do
		status=0
		ollama_fetch_verified "$asset" "$cache" || status=$?
		[[ "$status" -eq 0 ]] || return "$status"
	done

	# An interrupted earlier swap can leave the old install aside: restore it.
	if [[ ! -e "$lib" && -d "$old" ]]; then
		ollama_root mv "$old" "$lib" || return 1
	fi
	ollama_root rm -rf "$staging" || return 1
	ollama_root install -d -m 755 "$OLLAMA_PREFIX/lib" "$staging" || return 1

	log_info "Extracting Ollama v$OLLAMA_VERSION"
	for asset in "${assets[@]}"; do
		if ! zstd -dc "$cache/$asset" | ollama_root tar -xf - -C "$staging" --no-same-owner; then
			log_error "Could not extract $asset; keeping the current install"
			ollama_root rm -rf "$staging"
			return 1
		fi
	done

	local got
	got=$(ollama_version_of "$staging/bin/ollama")
	if [[ "$got" != "$OLLAMA_VERSION" ]]; then
		log_error "The extracted Ollama reports version '${got:-none}', expected $OLLAMA_VERSION; keeping the current install"
		ollama_root rm -rf "$staging"
		return 1
	fi

	local bundles="base"
	[[ "$OLLAMA_WANT_ROCM" == "true" ]] && bundles="base rocm"
	printf 'version=%s\nbundles=%s\n' "$OLLAMA_VERSION" "$bundles" |
		ollama_root tee "$staging/lib/ollama/$OLLAMA_STAMP" >/dev/null || return 1

	if ! ollama_swap_into_place "$staging"; then
		ollama_root rm -rf "$staging"
		log_error "Could not move the new Ollama into place; the previous install is unchanged"
		return 1
	fi
	for asset in "${assets[@]}"; do
		rm -f "$cache/$asset"
	done
	return 0
}

# Describe what installing Ollama does before asking.
describe_ollama_installer() {
	echo "  obolup.sh installs Ollama v$OLLAMA_VERSION from its GitHub release and"
	echo "  verifies the download against a pinned sha256 first. It:"
	case "$(uname -s)" in
	Darwin*)
		echo "    • replaces /Applications/Ollama.app (~230 MB download) and starts it"
		;;
	Linux*)
		echo "    • installs ollama into $OLLAMA_PREFIX/bin and $OLLAMA_PREFIX/lib/ollama (sudo, ~1.5 GB"
		echo "      download; ~1 GB more for AMD ROCm), keeping the old copy until the new one works"
		echo "    • creates an 'ollama' system user if missing, and a sandboxed systemd service"
		echo "      that listens on the Docker bridge only${OLLAMA_BIND:+ ($OLLAMA_BIND:11434)}"
		echo "    • never installs GPU drivers or packages"
		;;
	esac
}

# Print how to install or upgrade Ollama later.
print_ollama_later() {
	echo ""
	echo "  Install or upgrade Ollama later with:"
	echo "    OBOL_INSTALL_OLLAMA=true obolup.sh"
	echo "  or install it yourself: https://ollama.com/download"
	echo ""
}

# ollama_consent <question>
# Ollama is optional, so it is installed or upgraded only on explicit consent:
# OBOL_INSTALL_OLLAMA=true, or "y" at a terminal prompt (default No).
# --yes alone does not install it.
ollama_consent() {
	local question="$1" choice=""
	case "${OBOL_INSTALL_OLLAMA:-}" in
	true | 1)
		log_info "OBOL_INSTALL_OLLAMA set — $question yes"
		OLLAMA_CONSENTED=true
		return 0
		;;
	esac
	if ! can_prompt; then
		if [[ "$ASSUME_YES" == "true" ]]; then
			log_dim "  --yes does not install Ollama; set OBOL_INSTALL_OLLAMA=true to include it"
		else
			log_dim "  Non-interactive: not installing Ollama (set OBOL_INSTALL_OLLAMA=true to include it)"
		fi
		return 1
	fi
	prompt_read choice "  $question [y/N]: " "n"
	if [[ "$choice" == [Yy]* ]]; then
		OLLAMA_CONSENTED=true
		return 0
	fi
	return 1
}

# ollama_wait_server <host> <seconds>: wait for the API to answer.
ollama_wait_server() {
	local host="$1" tries="$2" i
	for i in $(seq 1 "$tries"); do
		if curl -sf --max-time 2 "http://$host:11434/api/version" >/dev/null 2>&1; then
			return 0
		fi
		if [[ "$i" -lt "$tries" ]]; then
			sleep 1
		fi
	done
	return 1
}

# check_ollama_server [seconds]: report whether the Ollama server answers
# (waiting up to [seconds], default 1, e.g. after a restart) and how to start
# it if not.
check_ollama_server() {
	local host="${OLLAMA_BIND:-127.0.0.1}"
	if ollama_wait_server "$host" "${1:-1}"; then
		log_success "Ollama server is running on $host:11434"
		return 0
	fi
	log_warn "The Ollama server does not answer on $host:11434"
	case "$(uname -s)" in
	Darwin*) echo "  Start it with: open -a Ollama" ;;
	Linux*) echo "  Check it with: systemctl status ollama; journalctl -u ollama -e" ;;
	esac
	return 0
}

# install_ollama_linux: see the section comment above.
install_ollama_linux() {
	local arch
	case "$(uname -m)" in
	x86_64) arch="amd64" ;;
	aarch64 | arm64) arch="arm64" ;;
	*)
		log_warn "Ollama: unsupported architecture $(uname -m)"
		return 1
		;;
	esac

	local bin="$OLLAMA_PREFIX/bin/ollama" other=""
	other=$(command -v ollama 2>/dev/null || true)
	if [[ ! -x "$bin" && -n "$other" ]]; then
		log_warn "Ollama found at $other (v$(ollama_version_of "$other")), not installed by obolup.sh: leaving it alone"
		echo "  The k3d cluster reaches Ollama on the Docker bridge ($(ollama_docker_bridge_ip):11434);"
		echo "  make it listen there (OLLAMA_HOST), not on 0.0.0.0."
		return 0
	fi

	ollama_choose_bind
	ollama_gpu_report "$arch"

	local installed="" bundles="" need=false question=""
	if [[ -x "$bin" ]]; then
		installed=$(ollama_stamp_field version)
		bundles=$(ollama_stamp_field bundles)
		[[ -n "$installed" ]] || installed=$(ollama_version_of "$bin")
		# Ollama's install.sh adds lib/ollama/rocm* for AMD GPUs too.
		if compgen -G "$OLLAMA_PREFIX/lib/ollama/rocm*" >/dev/null; then
			bundles="$bundles rocm"
		fi
	fi

	if [[ -z "$installed" && -x "$bin" ]]; then
		log_warn "Ollama at $bin (version unknown)"
		need=true
		question="Reinstall Ollama v$OLLAMA_VERSION?"
	elif [[ -z "$installed" ]]; then
		log_info "Ollama is not installed (optional)"
		echo ""
		echo "  Ollama provides local AI inference for the Obol Stack."
		echo "  Without it, use cloud models via 'obol model setup'."
		echo ""
		need=true
		question="Install Ollama v$OLLAMA_VERSION now?"
	elif [[ "$installed" == "$OLLAMA_VERSION" ]]; then
		if [[ "$OLLAMA_WANT_ROCM" == "true" && "$bundles" != *rocm* ]]; then
			log_warn "Ollama v$installed is installed without the ROCm libraries"
			need=true
			question="Reinstall Ollama v$OLLAMA_VERSION with ROCm?"
		else
			log_success "Ollama v$installed is up to date"
		fi
	elif version_ge "$installed" "$OLLAMA_VERSION"; then
		log_success "Ollama v$installed is newer than the pinned v$OLLAMA_VERSION: leaving it"
	else
		log_warn "Ollama v$installed is older than pinned v$OLLAMA_VERSION"
		need=true
		question="Upgrade Ollama to v$OLLAMA_VERSION?"
	fi

	local binary_changed=false
	if [[ "$need" == "true" ]]; then
		describe_ollama_installer
		echo ""
		if ! ollama_preflight_linux; then
			print_ollama_later
			[[ -n "$installed" ]] || return 1
		elif ! ollama_consent "$question"; then
			log_warn "Skipping Ollama${installed:+ upgrade}"
			print_ollama_later
			[[ -n "$installed" ]] || return 1
		else
			local status=0
			ollama_install_linux_payload "$arch" || status=$?
			if [[ "$status" -ne 0 ]]; then
				log_warn "Ollama v$OLLAMA_VERSION was not installed${installed:+; v$installed is unchanged}"
				[[ -n "$installed" ]] || return 1
			else
				log_success "Ollama v$OLLAMA_VERSION installed in $OLLAMA_PREFIX"
				binary_changed=true
			fi
		fi
	fi

	# The service (and the bind address) is configured for any Ollama in
	# $OLLAMA_PREFIX, also when the binary is already up to date.
	if [[ "$OLLAMA_CONSENTED" != "true" ]] && ! sudo_available; then
		log_warn "Not checking the ollama service: sudo needs a password and there is no terminal"
		return 0
	fi
	ollama_configure_service "$binary_changed" || log_warn "Could not configure the ollama service (non-fatal)"
	check_ollama_server 15
	# Only once the server really answers on the bridge: a profile line
	# pointing at an address nothing listens on would break the CLI.
	if [[ -n "$OLLAMA_BIND" ]] && ollama_wait_server "$OLLAMA_BIND" 1; then
		ollama_configure_shell_env
	fi
	return 0
}

# install_ollama_macos: the signed Ollama.app from the release, verified
# against its pinned sha256 and swapped into /Applications. Ollama's own
# defaults are kept: Docker Desktop reaches the app's 127.0.0.1:11434 through
# host.docker.internal, which is what the stack's llm/ollama Endpoints use.
install_ollama_macos() {
	local app="/Applications/Ollama.app" installed="" other
	if [[ -d "$app" ]]; then
		installed=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$app/Contents/Info.plist" 2>/dev/null || true)
	else
		other=$(command -v ollama 2>/dev/null || true)
		if [[ -n "$other" ]]; then
			log_success "Ollama found at $other (v$(ollama_version_of "$other")), not the app: leaving it alone"
			echo "  (Homebrew: brew upgrade ollama)"
			check_ollama_server
			return 0
		fi
	fi

	local question
	if [[ -z "$installed" ]]; then
		log_info "Ollama is not installed (optional)"
		echo ""
		echo "  Ollama provides local AI inference for the Obol Stack."
		echo "  Without it, use cloud models via 'obol model setup'."
		echo ""
		question="Install Ollama v$OLLAMA_VERSION now?"
	elif version_ge "$installed" "$OLLAMA_VERSION"; then
		log_success "Ollama v$installed is up to date"
		check_ollama_server
		return 0
	else
		log_warn "Ollama v$installed is older than pinned v$OLLAMA_VERSION"
		question="Upgrade Ollama to v$OLLAMA_VERSION?"
	fi

	describe_ollama_installer
	echo ""
	if [[ ! -w /Applications ]]; then
		log_warn "/Applications is not writable by $(id -un): install Ollama from https://ollama.com/download"
		[[ -n "$installed" ]] && return 0
		return 1
	fi
	if ! command_exists curl || ! command_exists ditto; then
		log_warn "Installing Ollama needs curl and ditto"
		return 1
	fi
	if ! ollama_consent "$question"; then
		log_warn "Skipping Ollama${installed:+ upgrade}"
		print_ollama_later
		[[ -n "$installed" ]] && return 0
		return 1
	fi

	local cache status=0
	cache=$(ollama_cache_dir)
	ollama_fetch_verified "Ollama-darwin.zip" "$cache" || status=$?
	if [[ "$status" -ne 0 ]]; then
		[[ -n "$installed" ]] && return 0
		return 1
	fi

	local staging="/Applications/.Ollama.obolup-new"
	rm -rf "$staging"
	if ! ditto -x -k "$cache/Ollama-darwin.zip" "$staging" || [[ ! -d "$staging/Ollama.app" ]]; then
		log_error "Could not unpack Ollama-darwin.zip; keeping the current install"
		rm -rf "$staging"
		[[ -n "$installed" ]] && return 0
		return 1
	fi

	local was_running=false
	if pgrep -x Ollama >/dev/null 2>&1; then
		was_running=true
		osascript -e 'tell application "Ollama" to quit' >/dev/null 2>&1 || true
		sleep 2
		pkill -x Ollama 2>/dev/null || true
	fi
	if [[ -d "$app" ]] && ! mv "$app" "$staging/Ollama.app.old"; then
		log_error "Could not move the old Ollama.app aside; keeping it"
		rm -rf "$staging"
		return 0
	fi
	if ! mv "$staging/Ollama.app" "$app"; then
		[[ -d "$staging/Ollama.app.old" ]] && mv "$staging/Ollama.app.old" "$app"
		log_error "Could not move the new Ollama.app into place; the previous install is unchanged"
		rm -rf "$staging"
		return 0
	fi
	rm -rf "$staging"
	rm -f "$cache/Ollama-darwin.zip"
	log_success "Ollama v$OLLAMA_VERSION installed in $app"

	local cli="$app/Contents/Resources/ollama"
	if [[ "$(readlink /usr/local/bin/ollama 2>/dev/null || true)" != "$cli" ]]; then
		if [[ -w /usr/local/bin ]]; then
			ln -sf "$cli" /usr/local/bin/ollama && log_success "Linked /usr/local/bin/ollama"
		else
			log_dim "  For the ollama command: sudo ln -sf $cli /usr/local/bin/ollama (or let Ollama.app offer it)"
		fi
	fi

	if [[ -z "$installed" || "$was_running" == "true" ]]; then
		open -a Ollama --args hidden 2>/dev/null || true
	fi
	check_ollama_server 15
	echo "  Then pull a model with: obol model pull"
	return 0
}

# Install or upgrade Ollama (optional; only with consent, see ollama_consent).
install_ollama() {
	case "$(uname -s)" in
	Linux*) install_ollama_linux ;;
	Darwin*) install_ollama_macos ;;
	*) return 0 ;;
	esac
}

# Install all dependencies
install_dependencies() {
	log_info "Checking and installing dependencies..."
	echo ""

	# Ensure OBOL_BIN_DIR is in PATH for the current process so that
	# binaries installed here (helm, helmfile, etc.) are immediately
	# available to each other and to later steps like `obol bootstrap`.
	if ! echo "$PATH" | grep -q "$OBOL_BIN_DIR"; then
		export PATH="$OBOL_BIN_DIR:$PATH"
	fi

	install_tools || true
	install_ollama || log_warn "Ollama installation skipped (continuing...)"

	echo ""
	log_success "Dependencies check complete"
}

# Check if obol.stack hostname is configured in /etc/hosts
check_hosts_file() {
	log_info "Checking /etc/hosts for obol.stack entry..."

	# Check if /etc/hosts contains obol.stack (exact hostname, not e.g. dev.obol.stack)
	if grep -E "^[^#]*[[:space:]]obol\.stack([[:space:]]|$)" /etc/hosts >/dev/null 2>&1; then
		# Check if it points to localhost (127.0.0.1 or ::1)
		if grep -E "^(127\.0\.0\.1|::1)[[:space:]]([^#]*[[:space:]])?obol\.stack([[:space:]]|$)" /etc/hosts >/dev/null 2>&1; then
			log_success "obol.stack already configured in /etc/hosts"
			return 0
		else
			log_warn "obol.stack found in /etc/hosts but not pointing to localhost"
			return 1
		fi
	fi

	# Entry not found
	return 1
}

# Print the manual /etc/hosts instructions.
print_hosts_instructions() {
	local hosts_entry="$1"
	echo ""
	echo "Please add this line to /etc/hosts yourself:"
	echo ""
	echo "  $hosts_entry"
	echo ""
	echo "For example:"
	echo "  echo '$hosts_entry' | sudo tee -a /etc/hosts"
	echo ""
}

# Add obol.stack entry to /etc/hosts
update_hosts_file() {
	log_info "Adding obol.stack to /etc/hosts..."

	local hosts_entry="127.0.0.1 obol.stack"

	# Idempotency guard: skip the append if a localhost entry already exists
	# (protects against duplicates on re-run, even if the caller's check changes)
	if grep -E "^(127\.0\.0\.1|::1)[[:space:]]([^#]*[[:space:]])?obol\.stack([[:space:]]|$)" /etc/hosts >/dev/null 2>&1; then
		log_success "obol.stack already configured in /etc/hosts, skipping"
		return 0
	fi

	if [[ "$(id -u)" != "0" ]] && ! command_exists sudo; then
		log_warn "sudo not available, cannot update /etc/hosts automatically"
		print_hosts_instructions "$hosts_entry"
		return 1
	fi

	# Never let sudo wait for a password nobody can type.
	if ! sudo_available; then
		log_warn "Skipping /etc/hosts update: sudo needs a password and there is no terminal to enter it"
		print_hosts_instructions "$hosts_entry"
		return 1
	fi

	if [[ "$(id -u)" == "0" ]] || sudo -n true 2>/dev/null; then
		# Already root, cached credentials, or NOPASSWD configured
		log_info "Updating /etc/hosts with existing privileges..."
	else
		# Will need password - inform user
		echo ""
		log_warn "Administrator privileges required to update /etc/hosts"
		echo ""
		echo "Please enter your password when prompted to add:"
		echo "  $hosts_entry"
		echo ""
	fi

	# Try to append to /etc/hosts with sudo
	if echo "$hosts_entry" | sudo_cmd tee -a /etc/hosts >/dev/null 2>&1; then
		log_success "Added obol.stack to /etc/hosts"
		return 0
	fi

	log_warn "Failed to update /etc/hosts"
	print_hosts_instructions "$hosts_entry"
	return 1
}

# Check and configure /etc/hosts entry for obol.stack
configure_hosts_file() {
	if ! check_hosts_file; then
		# Non-fatal: the stack works without it, and `obol stack up` retries.
		update_hosts_file || true
	fi

	# Note: wildcard *.obol.stack DNS is handled by a local DNS resolver
	# that starts automatically with 'obol stack up'. The /etc/hosts entry
	# above provides baseline resolution for the root domain (obol.stack).
	log_info "Wildcard *.obol.stack DNS will be configured on first 'obol stack up'"
}


# Detect appropriate shell profile file (NVM-style detection)
detect_shell_profile() {
	local profile=""

	# Check for environment override
	if [[ -n "${PROFILE:-}" ]] && [[ -f "${PROFILE}" ]]; then
		echo "${PROFILE}"
		return 0
	fi

	# Shell-specific detection based on $SHELL
	if [[ "${SHELL:-}" == *"bash"* ]]; then
		# Bash: prefer .bashrc (interactive shells), fallback to .bash_profile (login shells)
		if [[ -f "$HOME/.bashrc" ]]; then
			echo "$HOME/.bashrc"
			return 0
		elif [[ -f "$HOME/.bash_profile" ]]; then
			echo "$HOME/.bash_profile"
			return 0
		fi
	elif [[ "${SHELL:-}" == *"zsh"* ]]; then
		# Zsh: prefer .zshrc (interactive), fallback to .zprofile (login)
		local zdotdir="${ZDOTDIR:-$HOME}"
		if [[ -f "$zdotdir/.zshrc" ]]; then
			echo "$zdotdir/.zshrc"
			return 0
		elif [[ -f "$zdotdir/.zprofile" ]]; then
			echo "$zdotdir/.zprofile"
			return 0
		fi
	fi

	# Fallback: scan for first existing file
	for rc in .profile .bashrc .bash_profile .zprofile .zshrc; do
		if [[ -f "$HOME/$rc" ]]; then
			echo "$HOME/$rc"
			return 0
		fi
	done

	# Default: .bashrc for interactive shells (most common)
	echo "$HOME/.bashrc"
}

# Print manual PATH configuration instructions
print_path_instructions() {
	local profile_file="$1"

	echo ""
	log_info "Manual setup instructions:"
	echo ""
	echo "  Add this line to your shell profile ($profile_file):"
	echo ""
	echo "    export PATH=\"$OBOL_BIN_DIR:\$PATH\""
	echo ""
	echo "  Then reload your profile:"
	echo ""
	echo "    source $profile_file"
	echo ""
	log_dim "  Or export for current session only:"
	echo ""
	echo "    export PATH=\"$OBOL_BIN_DIR:\$PATH\""
	echo ""
}

# Add PATH export to profile file
add_to_profile() {
	local profile="$1"
	local path_export="export PATH=\"$OBOL_BIN_DIR:\$PATH\""

	log_info "Adding to PATH in $profile"

	# Create profile directory if needed
	mkdir -p "$(dirname "$profile")"

	# Create file if it doesn't exist
	touch "$profile"

	# Add PATH export with comment
	{
		echo ""
		echo "# Added by Obol Stack installer"
		echo "$path_export"
	} >>"$profile"

	log_success "Added to PATH in $profile"
}


# Configure PATH with shell detection and user consent
# Detects the appropriate shell profile file based on $SHELL and existing files.
# In interactive mode, asks user whether to auto-modify or show manual instructions.
# In non-interactive mode (CI/CD), prints manual instructions only unless OBOL_MODIFY_PATH=yes.
configure_path() {
	# Detect appropriate profile file
	local profile
	profile=$(detect_shell_profile)

	# Check if already persisted in the shell profile
	if [[ -f "$profile" ]] && grep -qF "$OBOL_BIN_DIR" "$profile" 2>/dev/null; then
		log_success "OBOL_BIN_DIR already configured in $profile"
		return 0
	fi

	# Check if already on the current PATH (e.g. set by a prior run or parent
	# shell). No point prompting if the binary is already reachable.
	if echo "$PATH" | grep -qF "$OBOL_BIN_DIR"; then
		log_success "$OBOL_BIN_DIR is already on PATH"
		return 0
	fi

	# Prompt via /dev/tty when possible (works even with curl | bash).
	# --yes auto-picks option 1 (add to profile).
	if [[ "$ASSUME_YES" == "true" ]] || can_prompt; then
		echo ""
		log_info "To use 'obol' command, $OBOL_BIN_DIR needs to be in your PATH"
		echo ""
		log_dim "  Detected shell profile: $profile"
		echo ""
		echo "  Options:"
		echo "    1. Automatically add to $profile (recommended)"
		echo "    2. Show manual instructions"
		echo ""

		local choice=""
		if [[ "$ASSUME_YES" == "true" ]]; then
			choice="1"
			log_info "--yes set — adding $OBOL_BIN_DIR to $profile"
		else
			prompt_read choice "Choose [1/2]: " "2"
		fi

		case "$choice" in
		1)
			add_to_profile "$profile"
			echo ""
			log_info "PATH updated for future sessions"
			echo ""
			log_dim "  To use immediately in this session, run:"
			echo ""
			echo "    export PATH=\"$OBOL_BIN_DIR:\$PATH\""
			echo ""
			;;
		*)
			print_path_instructions "$profile"
			;;
		esac
	else
		# Non-interactive (CI/CD, no terminal, OBOL_NONINTERACTIVE=true):
		# only modify the profile when explicitly asked.
		if [[ "${OBOL_MODIFY_PATH:-no}" == "yes" ]]; then
			add_to_profile "$profile"
			log_info "Will be available in new shell sessions"
		else
			print_path_instructions "$profile"
		fi
	fi
}

# stack_state prints the state of the stack configured in OBOL_CONFIG_DIR:
#   none     no stack initialised (no .stack-id)
#   running  initialised and the cluster API answers
#   stopped  initialised but the cluster API does not answer
stack_state() {
	if [[ ! -f "$OBOL_CONFIG_DIR/.stack-id" ]]; then
		echo "none"
		return 0
	fi

	local kubeconfig="$OBOL_CONFIG_DIR/kubeconfig.yaml"
	local kubectl_bin="${OBOL_KUBECTL:-}"
	if [[ -z "$kubectl_bin" && -x "$OBOL_BIN_DIR/kubectl" ]]; then
		kubectl_bin="$OBOL_BIN_DIR/kubectl"
	fi
	if [[ -z "$kubectl_bin" ]]; then
		kubectl_bin=$(command -v kubectl 2>/dev/null || true)
	fi

	if [[ -f "$kubeconfig" && -n "$kubectl_bin" ]] &&
		"$kubectl_bin" --kubeconfig "$kubeconfig" --request-timeout=5s get --raw=/readyz >/dev/null 2>&1; then
		echo "running"
	else
		echo "stopped"
	fi
}

# upgrade_running_stack offers to bring an already-running stack up to the
# obol version just installed (`obol stack up` applies the new defaults,
# charts and migrations). It restarts services, so it is a question, default
# yes, on a terminal; without one it only runs with --yes or
# OBOL_UPGRADE_STACK=true and otherwise prints the command.
upgrade_running_stack() {
	local installed stack_version
	installed=$("$OBOL_BIN_DIR/obol" version 2>/dev/null | awk '/^Version:/ {print $2; exit}')
	# Written by `obol stack up` since 0.17.1; absent for older stacks.
	stack_version=$(tr -d '[:space:]' <"$OBOL_CONFIG_DIR/.stack-version" 2>/dev/null || true)

	log_success "Your Obol Stack is running"
	if [[ -n "$installed" && "$stack_version" == "$installed" ]]; then
		echo ""
		echo "  It is already on obol $installed."
		echo "  Check the stack's health:  obol doctor"
		echo ""
		return 0
	fi

	echo ""
	echo "  The stack was last brought up by ${stack_version:+obol }${stack_version:-an earlier obol release}; you installed obol ${installed:-a new version}."
	echo "  Upgrading it restarts LiteLLM and the x402 services (about a minute; paid requests in flight will fail)."
	echo ""

	local upgrade=false
	if [[ "${OBOL_UPGRADE_STACK:-}" == "1" || "${OBOL_UPGRADE_STACK:-}" == "true" ]]; then
		upgrade=true
	elif confirm "Upgrade the running stack now (obol stack up)?" "y"; then
		upgrade=true
	fi

	if [[ "$upgrade" != "true" ]]; then
		log_dim "  Not upgrading the stack now. Finish the update later with:"
		echo ""
		echo "    obol stack up"
		echo ""
		return 0
	fi

	echo ""
	if run_obol stack up; then
		return 0
	fi
	log_error "obol stack up failed"
	echo ""
	log_info "Check what is wrong with: obol doctor"
	log_info "Then retry with:          obol stack up"
	echo ""
	print_ollama_env_reminder # main stops here under set -e
	return 1
}

# Print the manual "start the stack" instructions.
print_start_instructions() {
	echo "  To start the cluster, run:"
	echo ""
	echo "    obol stack init"
	echo "    obol stack up"
	echo ""
	log_dim "  Then open your browser to: http://obol.stack"
	echo ""
}

# Print post-install instructions
print_instructions() {
	local install_mode="$1"

	echo ""
	if [[ "$install_mode" == "upgrade" ]]; then
		log_success "Obol Stack upgrade complete!"
	else
		log_success "Obol Stack installation complete!"
	fi
	echo ""

	if [[ ! -x "$OBOL_BIN_DIR/obol" ]]; then
		log_dim "  Verify installation:"
		echo ""
		echo "    obol version"
		echo ""
		print_start_instructions
		return 0
	fi

	local state
	state=$(stack_state)

	case "$state" in
	running)
		upgrade_running_stack
		return $?
		;;
	stopped)
		log_info "An Obol Stack is configured but not running"
		echo ""
		if confirm "Start it now (obol stack up)?" "y"; then
			echo ""
			if run_obol stack up; then
				return 0
			fi
			log_error "obol stack up failed"
			echo ""
			log_info "Check what is wrong with: obol doctor"
			log_info "Then retry with:          obol stack up"
			echo ""
			print_ollama_env_reminder # main stops here under set -e
			return 1
		fi
		log_dim "  Not starting the stack now. Start it later with:"
		echo ""
		echo "    obol stack up"
		echo ""
		return 0
		;;
	esac

	# No stack yet: offer the full bootstrap (init + up + open the browser).
	if [[ "$ASSUME_YES" != "true" ]] && ! can_prompt; then
		# Non-interactive (CI/CD, no terminal) - show manual instructions
		log_dim "  Verify installation:"
		echo ""
		echo "    obol version"
		echo ""
		print_start_instructions
		return 0
	fi

	echo ""
	log_info "Would you like to start the cluster now?"
	echo ""
	echo "  This will:"
	echo "    • Initialize cluster configuration"
	echo "    • Start the Obol Stack"
	echo "    • Open your browser to http://obol.stack"
	echo ""

	if ! confirm "Start cluster now?" "n"; then
		echo ""
		log_info "To start the cluster later, run:"
		echo ""
		echo "    obol stack init"
		echo "    obol stack up"
		echo ""
		log_dim "  Then open your browser to: http://obol.stack"
		echo ""
		return 0
	fi

	echo ""
	log_info "Starting bootstrap process..."

	# Run obol bootstrap
	if run_obol bootstrap; then
		return 0
	fi

	log_error "Bootstrap failed"
	echo ""
	log_info "You can start the cluster manually with:"
	echo ""
	echo "    obol stack init"
	echo "    obol stack up"
	echo "    obol agent init"
	echo ""
	print_ollama_env_reminder # main stops here under set -e
	return 1
}

# Main installation flow
main() {
	# Prevent recursive installation loops
	if [[ "${OBOL_INSTALLING:-}" == "true" ]]; then
		log_error "Installation already in progress (recursive loop detected)"
		log_error "This usually means obolup.sh was called from within itself"
		exit 1
	fi
	export OBOL_INSTALLING=true

	echo ""
	echo -e "${OBOL_GREEN}${BOLD}"
	echo "   ██████╗ ██████╗  ██████╗ ██╗         ███████╗████████╗ █████╗  ██████╗██╗  ██╗"
	echo "  ██╔═══██╗██╔══██╗██╔═══██╗██║         ██╔════╝╚══██╔══╝██╔══██╗██╔════╝██║ ██╔╝"
	echo "  ██║   ██║██████╔╝██║   ██║██║         ███████╗   ██║   ███████║██║     █████╔╝"
	echo "  ██║   ██║██╔══██╗██║   ██║██║         ╚════██║   ██║   ██╔══██║██║     ██╔═██╗"
	echo "  ╚██████╔╝██████╔╝╚██████╔╝███████╗    ███████║   ██║   ██║  ██║╚██████╗██║  ██╗"
	echo "   ╚═════╝ ╚═════╝  ╚═════╝ ╚══════╝    ╚══════╝   ╚═╝   ╚═╝  ╚═╝ ╚═════╝╚═╝  ╚═╝"
	echo -e "${NC}"
	echo -e "   ${OBOL_MUTED}Decentralised infrastructure for AI agents${NC}"
	echo ""

	# Detect installation mode
	local install_mode
	install_mode=$(detect_installation_mode)

	if [[ "$install_mode" == "upgrade" ]]; then
		log_info "Existing installation detected - upgrading..."
		# Show current version if available
		if [[ -f "$OBOL_BIN_DIR/obol" ]]; then
			local current_version
			current_version=$("$OBOL_BIN_DIR/obol" version 2>/dev/null || echo "unknown")
			if [[ -n "$current_version" ]]; then
				log_info "Current version: $current_version"
			fi
		fi
	else
		log_info "Fresh installation starting..."
	fi

	if [[ "$NONINTERACTIVE" == "true" ]]; then
		log_dim "  OBOL_NONINTERACTIVE=true: no prompts, optional steps are skipped"
	elif [[ "$ASSUME_YES" != "true" ]] && ! can_prompt; then
		log_dim "  No terminal available: no prompts, optional steps are skipped"
	fi

	# Check Docker prerequisites (only required for k3d backend, not k3s)
	if [[ "${OBOL_BACKEND:-k3d}" != "k3s" ]]; then
		if ! check_docker; then
			log_error "Docker requirements not met"
			echo ""
			log_dim "  If you want to use the k3s backend (no Docker required), run:"
			echo "    OBOL_BACKEND=k3s $0"
			exit 1
		fi
	else
		log_info "Backend: k3s (Docker not required)"
	fi
	echo ""

	# Check host prerequisites (npm/Node.js, etc.) before starting installs
	if ! check_prerequisites; then
		exit 1
	fi

	create_directories
	install_obol_binary
	copy_bootstrap_script
	install_dependencies
	configure_hosts_file
	configure_path
	print_instructions "$install_mode"
	print_ollama_env_reminder

	echo ""
	log_success "Setup complete!"
}

# Run main. OBOLUP_SOURCE_ONLY=1 only defines the functions (tests source
# the script); curl | bash and ./obolup.sh always run the installer.
if [[ "${OBOLUP_SOURCE_ONLY:-}" != "1" ]]; then
	main "$@"
fi
