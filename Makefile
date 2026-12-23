SHELL := /bin/sh

EXT_DIR := editors/vscode
EXT_NAME := bcl-vscode
EXT_PUBLISHER := oarkflow
EXT_VERSION := 0.1.0
EXT_ID := $(EXT_PUBLISHER).$(EXT_NAME)-$(EXT_VERSION)
GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)
LSP_BIN_DIR := $(EXT_DIR)/bin/$(GOOS)-$(GOARCH)
LSP_BIN := $(LSP_BIN_DIR)/bcl-lsp
CLI_BIN := $(LSP_BIN_DIR)/bcl
ifeq ($(GOOS),windows)
LSP_BIN := $(LSP_BIN_DIR)/bcl-lsp.exe
CLI_BIN := $(LSP_BIN_DIR)/bcl.exe
endif

VSCODE_EXTENSIONS_DIR ?= $(HOME)/.vscode/extensions
VSCODE_EXTENSION_LINK := $(VSCODE_EXTENSIONS_DIR)/$(EXT_ID)

.PHONY: test vet check build vscode-extension vscode-extension-deps vscode-extension-lsp vscode-extension-install vscode-extension-reload install-extension reload-vscode bench clean-extension-bin

vscode-extension: vscode-extension-deps vscode-extension-lsp
	cd $(EXT_DIR) && npm run compile

vscode-extension-deps:
	cd $(EXT_DIR) && npm install

# Both binaries are bundled so the extension works in any window, not only when
# the BCL repository itself is the open folder.
vscode-extension-lsp:
	mkdir -p $(LSP_BIN_DIR)
	go build -o $(LSP_BIN) ./cmd/bcl-lsp
	go build -o $(CLI_BIN) ./cmd/bcl

vscode-extension-install: vscode-extension
	mkdir -p $(VSCODE_EXTENSIONS_DIR)
	rm -rf $(VSCODE_EXTENSION_LINK)
	ln -s $(CURDIR)/$(EXT_DIR) $(VSCODE_EXTENSION_LINK)
	@echo "Installed $(EXT_ID) -> $(VSCODE_EXTENSION_LINK)"

vscode-extension-reload:
	code --reuse-window $(CURDIR)
	sleep 1
ifeq ($(GOOS),darwin)
	@osascript -e 'tell application "Visual Studio Code" to activate' >/dev/null 2>&1 || true
	@osascript -e 'tell application "System Events" to tell process "Code" to keystroke "r" using {command down}' >/dev/null 2>&1 || echo "VS Code reload could not be automated. Run 'Developer: Reload Window' from the Command Palette."
else
	@code --command workbench.action.reloadWindow >/dev/null 2>&1 || echo "VS Code reload could not be automated. Run 'Developer: Reload Window' from the Command Palette."
endif

install-extension: vscode-extension-install vscode-extension-reload

reload-vscode: vscode-extension-reload

bench:
	go test -run '^$$' -bench . -benchmem -count=1

clean-extension-bin:
	rm -rf $(EXT_DIR)/bin

test:
	go test -count=1 ./...

vet:
	go vet ./...

check: vet test
	go run ./cmd/bcl fmt --check examples/next
	go run ./cmd/bcl check examples/next

build:
	mkdir -p bin
	go build -o bin/bcl ./cmd/bcl
	go build -o bin/bcl-lsp ./cmd/bcl-lsp
