# claude-sessions — build + deploy targets.
#
# Common flows:
#   make             # build per-arch binaries into ./bin
#   make install     # copy the current-host arch's binary to ~/.local/bin
#   make update      # git pull; install only when it brought new commits
#   make deploy-linux-amd64 HOST=user@server   # scp the linux/amd64 binary
#   make deploy-linux-arm64 HOST=user@pi       # scp the linux/arm64 binary
#
# Personal shortcuts (e.g. a named `deploy-myserver` target) go in
# Makefile.local (gitignored, auto-included). See the README for an example.

BIN          := claude-sessions
BIN_DIR      := bin
LDFLAGS      := -s -w
GO_BUILD     := go build -trimpath -ldflags='$(LDFLAGS)'

PLATFORMS    := darwin/arm64 linux/amd64 linux/arm64

# Local install dir is on THIS machine; remote install dir is relative to
# the destination user's home (scp resolves relative paths there).
INSTALL_DIR        ?= $$HOME/.local/bin
REMOTE_INSTALL_DIR ?= .local/bin

# HOST is required for deploy-linux-* targets. Override on the command line:
#   make deploy-linux-amd64 HOST=user@server
HOST ?=

.PHONY: all build install update deploy-linux-amd64 deploy-linux-arm64 clean run

all: build

# Build per-arch binaries into ./bin. One file per target platform.
build:
	@mkdir -p $(BIN_DIR)
	@for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  echo "→ $$os/$$arch"; \
	  GOOS=$$os GOARCH=$$arch $(GO_BUILD) -o $(BIN_DIR)/$(BIN)-$$os-$$arch .; \
	done

# rm before cp: cp over an existing file keeps the inode, and macOS caches
# code signatures per-inode — the next exec gets SIGKILL "Code Signature
# Invalid". Unlinking first gives the copy a fresh inode.
install: build
	@os=$$(go env GOOS); arch=$$(go env GOARCH); \
	  mkdir -p $(INSTALL_DIR); \
	  rm -f $(INSTALL_DIR)/$(BIN); \
	  cp $(BIN_DIR)/$(BIN)-$$os-$$arch $(INSTALL_DIR)/$(BIN); \
	  echo "installed → $(INSTALL_DIR)/$(BIN)  ($$os/$$arch)"

# Fast-forward only. The sub-make re-reads the Makefile the pull brought in.
update:
	@old=$$(git rev-parse HEAD) || exit 1; \
	  git pull --ff-only || exit 1; \
	  if [ "$$old" = "$$(git rev-parse HEAD)" ]; then \
	    echo "no changes, install skipped"; \
	  else \
	    $(MAKE) install; \
	  fi

deploy-linux-amd64: build
	@if [ -z "$(HOST)" ]; then echo "error: set HOST=user@host (or just host)"; exit 1; fi
	ssh $(HOST) 'mkdir -p $(REMOTE_INSTALL_DIR)'
	scp $(BIN_DIR)/$(BIN)-linux-amd64 $(HOST):$(REMOTE_INSTALL_DIR)/$(BIN).new
	ssh $(HOST) 'chmod +x $(REMOTE_INSTALL_DIR)/$(BIN).new && mv $(REMOTE_INSTALL_DIR)/$(BIN).new $(REMOTE_INSTALL_DIR)/$(BIN)'
	@echo "deployed to $(HOST):$(REMOTE_INSTALL_DIR)/$(BIN)"

deploy-linux-arm64: build
	@if [ -z "$(HOST)" ]; then echo "error: set HOST=user@host (or just host)"; exit 1; fi
	ssh $(HOST) 'mkdir -p $(REMOTE_INSTALL_DIR)'
	scp $(BIN_DIR)/$(BIN)-linux-arm64 $(HOST):$(REMOTE_INSTALL_DIR)/$(BIN).new
	ssh $(HOST) 'chmod +x $(REMOTE_INSTALL_DIR)/$(BIN).new && mv $(REMOTE_INSTALL_DIR)/$(BIN).new $(REMOTE_INSTALL_DIR)/$(BIN)'
	@echo "deployed to $(HOST):$(REMOTE_INSTALL_DIR)/$(BIN)"

run: build
	@os=$$(go env GOOS); arch=$$(go env GOARCH); ./$(BIN_DIR)/$(BIN)-$$os-$$arch

clean:
	rm -rf $(BIN_DIR)

# Optional per-developer overrides — define personal deploy shortcuts here.
-include Makefile.local
