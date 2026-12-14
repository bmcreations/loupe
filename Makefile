BINARY := loupe
GOFLAGS := -trimpath

# A checkout's agent label. dev.bmcreations.loupe is Loupe.app's.
LABEL := dev.bmcreations.loupe.dev
PLIST := $(HOME)/Library/LaunchAgents/$(LABEL).plist
# Where a checkout's agent-install wrote its plist before the label moved.
LEGACY_PLIST := $(HOME)/Library/LaunchAgents/dev.bmcreations.loupe.plist
GUI   := gui/$(shell id -u)

.PHONY: build composeagent a11ydump extrelay simcap camfeed apksim xcrunner test vet windows-check fmt run synthetic clean dist \
	agent-install agent-uninstall agent-restart agent-status agent-log \
	mac-test mac-helpers mac-app mac-agent-check mac-sign-preflight mac-signed mac-zip mac-appcast mac-release mac-publish release-facts \
	release-venv release-test

# A checkout can add its own targets in private.mk, which is not part of this
# repo. One that sets SIMCAP_FROM_SOURCE replaces the simcap target below with
# its own.
.DEFAULT_GOAL := build
-include private.mk

build:
	go build $(GOFLAGS) -o $(BINARY) ./cmd/loupe

# The Compose inspector agent (internal/composetree). Its output is committed
# and pinned, so build needs neither the NDK nor d8; rerun this after changing
# tools/composeagent and repin SHA256 in internal/composetree/agent.go.
NDK         ?= $(HOME)/Library/Android/sdk/ndk/29.0.14206865
ANDROID_JAR ?= $(HOME)/Library/Android/sdk/platforms/android-36/android.jar
D8          ?= $(HOME)/Library/Android/sdk/build-tools/36.0.0/d8
NDK_BIN     := $(NDK)/toolchains/llvm/prebuilt/darwin-x86_64/bin
COMPOSE_OUT := internal/composetree/agent

composeagent:
	$(NDK_BIN)/aarch64-linux-android29-clang -shared -fPIC -O2 -llog tools/composeagent/agent.c -o $(COMPOSE_OUT)/libloupecompose-arm64-v8a.so
	$(NDK_BIN)/x86_64-linux-android29-clang -shared -fPIC -O2 -llog tools/composeagent/agent.c -o $(COMPOSE_OUT)/libloupecompose-x86_64.so
	rm -rf .build/composeagent && mkdir -p .build/composeagent/classes
	javac -source 17 -target 17 -Xlint:-options -cp $(ANDROID_JAR) -d .build/composeagent/classes \
		$$(find tools/composeagent/src -name '*.java')
	cd .build/composeagent/classes && jar cf ../classes.jar .
	$(D8) --min-api 29 --lib $(ANDROID_JAR) --output .build/composeagent .build/composeagent/classes.jar
	cp .build/composeagent/classes.dex $(COMPOSE_OUT)/loupe-compose.dex

# The extension relay (internal/extrelay), for reverse on Firebase devices.
# Committed and pinned like the compose agent; rerun after changing
# tools/extrelay and repin SHA256 in internal/extrelay/relay.go.
extrelay:
	$(NDK_BIN)/aarch64-linux-android29-clang -O2 -Wall -Wextra -s tools/extrelay/relay.c -o internal/extrelay/relay/loupe-relay-arm64-v8a
	$(NDK_BIN)/x86_64-linux-android29-clang -O2 -Wall -Wextra -s tools/extrelay/relay.c -o internal/extrelay/relay/loupe-relay-x86_64

# The Android tree dump (internal/a11ydump). Committed and pinned like the
# compose agent; rerun after changing tools/a11ydump and repin SHA256 in
# internal/a11ydump/a11ydump.go.
a11ydump:
	rm -rf .build/a11ydump && mkdir -p .build/a11ydump/classes
	javac -source 17 -target 17 -Xlint:-options -cp $(ANDROID_JAR) -d .build/a11ydump/classes \
		$$(find tools/a11ydump/src -name '*.java')
	cd .build/a11ydump/classes && jar cf ../classes.jar .
	$(D8) --min-api 29 --lib $(ANDROID_JAR) --output .build/a11ydump .build/a11ydump/classes.jar
	cp .build/a11ydump/classes.dex internal/a11ydump/loupe-a11y.dex

# simcap, the iOS simulator and iPhone helper, lives in bmcreations/simcap.
# This clones it into .build/simcap-src (or updates the clone) and builds it
# with Xcode's swiftc. The server lists simulators only once .build/simcap
# exists. TEAM signs it with that team's Apple Development identity, so a
# phone's camera grant survives a rebuild; without it the build is ad hoc.
#
# simcap-bridge, the Rust helper that reads a cabled iPhone's accessibility
# tree over its own CoreDevice tunnel, is built and copied beside simcap when
# the cloned revision carries a `bridge` target. The `make -n bridge` probe
# keeps this a no-op against revisions that predate it, so `ui ios:` is
# unavailable rather than the build broken.
#
# .build/simcap.ref records the commit each build came from, and
# tools/simcap-guard.sh refuses to replace a simcap whose changes SIMCAP_REF
# does not carry, or one with no record: that build may be an unmerged branch a
# running server depends on. FORCE=1 replaces it anyway.
SIMCAP_REPO ?= https://github.com/bmcreations/simcap.git
SIMCAP_REF ?= main

ifndef SIMCAP_FROM_SOURCE
simcap:
	mkdir -p .build
	if [ -d .build/simcap-src/.git ]; then \
		git -C .build/simcap-src fetch -q --depth 1 origin $(SIMCAP_REF) && \
		git -C .build/simcap-src checkout -q --detach FETCH_HEAD; \
	else \
		rm -rf .build/simcap-src && \
		git clone -q --depth 1 --branch $(SIMCAP_REF) $(SIMCAP_REPO) .build/simcap-src; \
	fi
	FORCE=$(FORCE) tools/simcap-guard.sh .build/simcap-src $(SIMCAP_REF)
	$(MAKE) -C .build/simcap-src simcap TEAM=$(TEAM)
	cp .build/simcap-src/.build/simcap .build/simcap.new
	mv -f .build/simcap.new .build/simcap
	git -C .build/simcap-src rev-parse HEAD > .build/simcap.ref
	if $(MAKE) -C .build/simcap-src -n bridge >/dev/null 2>&1; then \
		$(MAKE) -C .build/simcap-src bridge TEAM=$(TEAM) && \
		cp .build/simcap-src/.build/simcap-bridge .build/simcap-bridge.new && \
		mv -f .build/simcap-bridge.new .build/simcap-bridge; \
	fi
endif

# loupe-camfeed writes the frames clients send for an AVD on Handset Camera
# into the camera Handset installs (internal/camfeed). Handset bundles a
# prebuilt copy beside its loupe; a checkout builds its own into .build.
camfeed:
	mkdir -p .build
	xcrun -sdk macosx swiftc -O -o .build/loupe-camfeed.new tools/camfeed/main.swift
	mv -f .build/loupe-camfeed.new .build/loupe-camfeed

# loupe-apksim-capture.dylib and loupe-apksim-enc stream an apksim instance
# (tools/apksim). apksim_engine loads the dylib as its SDL2: it re-exports the
# pack's libSDL2 and copies the engine's frames into shared memory, which the
# helper encodes as H.264. APKSIM_OUT moves both (the tests build into a temp
# dir). The dylib is arm64 and x86_64, for whichever pack loads it; the helper
# is built for this Mac. SIGN_ID signs both with that identity and the
# hardened runtime; without it they are signed ad hoc, which the engine
# accepts because its entitlements disable library validation. Either way
# each carries its own identifier.
APKSIM_OUT ?= .build
APKSIM_CFLAGS := -O2 -Wall -Wextra -mmacosx-version-min=13.0
APKSIM_SIGN = codesign --force --identifier $(1) $(if $(SIGN_ID),--options runtime --sign "$(SIGN_ID)",--sign -) $(2)

apksim:
	mkdir -p $(APKSIM_OUT)
	xcrun clang -dynamiclib -arch arm64 -arch x86_64 $(APKSIM_CFLAGS) -fvisibility=hidden -install_name @rpath/loupe-apksim-capture.dylib \
		-Wl,-reexport_library,tools/apksim/libSDL2.tbd tools/apksim/capture.c -o $(APKSIM_OUT)/loupe-apksim-capture.dylib.new
	xcrun clang $(APKSIM_CFLAGS) -c tools/apksim/enc/ringread.c -o $(APKSIM_OUT)/loupe-apksim-ringread.o
	xcrun -sdk macosx swiftc -O -import-objc-header tools/apksim/enc/ringread.h \
		tools/apksim/enc/main.swift tools/apksim/enc/encoder.swift $(APKSIM_OUT)/loupe-apksim-ringread.o \
		-o $(APKSIM_OUT)/loupe-apksim-enc.new
	rm -f $(APKSIM_OUT)/loupe-apksim-ringread.o
	$(call APKSIM_SIGN,dev.bmcreations.loupe.apksim-capture,$(APKSIM_OUT)/loupe-apksim-capture.dylib.new)
	$(call APKSIM_SIGN,dev.bmcreations.loupe.apksim-enc,$(APKSIM_OUT)/loupe-apksim-enc.new)
	mv -f $(APKSIM_OUT)/loupe-apksim-capture.dylib.new $(APKSIM_OUT)/loupe-apksim-capture.dylib
	mv -f $(APKSIM_OUT)/loupe-apksim-enc.new $(APKSIM_OUT)/loupe-apksim-enc

# The XCUITest runner that applies a physical iPhone's touches below iOS 27,
# signed with TEAM, a development team ID from Xcode's Accounts. Built once
# for any iPhone; the server installs and starts it with test-without-building.
# BUNDLE_PREFIX replaces dev.bmcreations.loupe in its bundle IDs, which a team
# other than the one that registered them needs.
xcrunner:
	@test -n "$(TEAM)" || { echo "usage: make xcrunner TEAM=<development team id>"; exit 2; }
	cd tools/xcrunner && xcodegen generate --quiet
	xcodebuild build-for-testing -project tools/xcrunner/LoupeRunner.xcodeproj -scheme LoupeRunner \
		-destination generic/platform=iOS -derivedDataPath .build/xcrunner-dd \
		DEVELOPMENT_TEAM=$(TEAM) $(if $(BUNDLE_PREFIX),LOUPE_BUNDLE_PREFIX=$(BUNDLE_PREFIX)) -allowProvisioningUpdates -quiet
	rm -rf .build/xcrunner && cp -R .build/xcrunner-dd/Build/Products .build/xcrunner

test:
	go test ./...
	node web/run-tests.mjs
	./scripts/check-private-paths.sh

vet:
	go vet ./...

# Keeps the Windows binary from `make dist` compiling. Vet also compiles the
# test files. Running loupe on Windows is not supported.
windows-check:
	GOOS=windows GOARCH=amd64 go build ./...
	GOOS=windows GOARCH=amd64 go vet ./...

fmt:
	gofmt -w .

# Validate the client half with no devices attached.
synthetic: build
	./$(BINARY) -synthetic -no-adb -no-simulators -no-ios-devices

run: build
	./$(BINARY)

# Cross-compile for the usual self-hosted targets. No cgo, so these are fully
# static and need nothing installed on the host they land on.
dist:
	@mkdir -p dist
	GOOS=darwin  GOARCH=arm64 go build $(GOFLAGS) -o dist/$(BINARY)-darwin-arm64  ./cmd/loupe
	GOOS=linux   GOARCH=amd64 go build $(GOFLAGS) -o dist/$(BINARY)-linux-amd64   ./cmd/loupe
	GOOS=linux   GOARCH=arm64 go build $(GOFLAGS) -o dist/$(BINARY)-linux-arm64   ./cmd/loupe
	GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -o dist/$(BINARY)-windows-amd64.exe ./cmd/loupe

clean:
	rm -rf $(BINARY) dist

# --- launchd ---------------------------------------------------------------
# The agent runs loupe-supervisor.sh, which runs a COPY of ./loupe and restarts
# onto a new build when ./loupe's sha256 changes. So `make build` is the deploy
# step: build, and the running server swaps itself within a couple of seconds.

#
# bootout returns before launchd has dropped the old service, and a bootstrap
# in that window fails with "5: Input/output error", leaving no agent loaded.
# So wait for the label to go, then retry the bootstrap.
#
# The agent runs from this checkout and finds simcap, simcap-bridge and the
# XCUITest runner in its .build, which a fresh checkout or worktree lacks.
#
# A checkout's agent used to run as dev.bmcreations.loupe, the label Loupe.app
# now owns. agent-install never unloads that label, because it may be
# Loupe.app's. It stops when the label is running a checkout's
# loupe-supervisor.sh, or when the plist under it would start one at the next
# login.
#
# It also stops when another loupe (Loupe.app, a Homebrew service, another
# agent) is listening on $(AGENT_PORT), and leaves that loupe running. A
# listener that is $(LABEL)'s own job, or its child, is the agent being
# replaced.
#
# Both checks run before the build: an old checkout supervisor watching this
# ./loupe would restart onto a new build the moment it was written.
AGENT_PORT := 18456
agent-install:
	@legacy=$$(launchctl print $(GUI)/dev.bmcreations.loupe 2>/dev/null | grep -o '[^ "]*loupe-supervisor\.sh' | head -n 1); \
	if [ -n "$$legacy" ]; then \
		echo "agent-install: dev.bmcreations.loupe, Loupe.app's label, is running a checkout's supervisor: $$legacy"; \
		echo "agent-install does not unload that label and changed nothing."; \
		exit 1; \
	fi; \
	if [ -f $(LEGACY_PLIST) ] && grep -q loupe-supervisor.sh $(LEGACY_PLIST); then \
		echo "agent-install: $(LEGACY_PLIST) would start a checkout's loupe under Loupe.app's label at the next login."; \
		echo "It is not loaded, so deleting that file stops nothing. Delete it, then run agent-install again."; \
		exit 1; \
	fi
	@job=$$(launchctl print $(GUI)/$(LABEL) 2>/dev/null | awk '$$1 == "pid" && $$2 == "=" { print $$3; exit }'); \
	for p in $$(lsof -nP -t -iTCP:$(AGENT_PORT) -sTCP:LISTEN 2>/dev/null | sort -u); do \
		if [ -n "$$job" ] && { [ "$$p" = "$$job" ] || [ "$$(ps -o ppid= -p $$p 2>/dev/null | tr -d ' ')" = "$$job" ]; }; then continue; fi; \
		echo "agent-install: port $(AGENT_PORT) is held by pid $$p ($$(ps -o comm= -p $$p 2>/dev/null)), not by $(LABEL)'s agent."; \
		echo "agent-install leaves it running. Quit that loupe, then run agent-install again."; \
		exit 1; \
	done
	@$(MAKE) --no-print-directory build
	@mkdir -p $(HOME)/Library/LaunchAgents
	@sed 's|__ROOT__|$(CURDIR)|g' launchd/$(LABEL).plist > $(PLIST)
	@launchctl bootout $(GUI)/$(LABEL) 2>/dev/null || true
	@for _ in $$(seq 1 20); do launchctl print $(GUI)/$(LABEL) >/dev/null 2>&1 || break; sleep 0.25; done
	@for i in 1 2 3; do \
		launchctl bootstrap $(GUI) $(PLIST) && break; \
		[ $$i = 3 ] && exit 1; sleep 1; \
	done
	@echo "loaded $(LABEL) -> $(PLIST)"
	@[ -e .build/simcap ] || echo "warning: no .build/simcap: no simulators or iPhones (make simcap)"
	@[ -e .build/simcap-bridge ] || echo "warning: no .build/simcap-bridge: no ui on a cabled iPhone (make simcap)"
	@[ -e .build/loupe-camfeed ] || echo "warning: no .build/loupe-camfeed: no live Handset Camera on emulators (make camfeed)"
	@[ -e .build/loupe-apksim-enc ] || echo "warning: no .build/loupe-apksim-enc: no apksim streaming (make apksim)"
	@[ -e .build/xcrunner ] || echo "warning: no .build/xcrunner: no touches on an iPhone below iOS 27 (make xcrunner TEAM=...)"

agent-uninstall:
	@launchctl bootout $(GUI)/$(LABEL) 2>/dev/null || true
	@rm -f $(PLIST)
	@echo "removed $(LABEL)"

agent-restart:
	@launchctl kickstart -k $(GUI)/$(LABEL)

agent-status:
	@launchctl print $(GUI)/$(LABEL) 2>/dev/null | grep -E 'state|pid|last exit|program' || echo "$(LABEL) is not loaded"

agent-log:
	@tail -n 40 -f loupe-run.log

# --- Loupe.app -------------------------------------------------------------
# The menu bar app that runs loupe as a login item (mac/). Its bundle holds
# Contents/Helpers/{loupe,loupe-agent,loupe-apksim-enc,loupe-apksim-capture.dylib},
# simcap's source in Contents/Resources/simcap-src, which the app builds with
# the person's own Xcode, and Sparkle.
#
# The version is loupe's tag without the v, as the release archives carry it,
# and the bundled loupe is built with the same -X main.version, so the app can
# tell after an update whether the loupe serving is the bundled one. simcap's
# source is taken at the commit action/setup pins, not SIMCAP_REF's main.
MAC_BUILD          := mac/build
MAC_STAGE          := $(MAC_BUILD)/stage
MAC_DD             := $(MAC_BUILD)/dd
MAC_APP            := $(MAC_BUILD)/Loupe.app
MAC_HELPERS        := $(MAC_APP)/Contents/Helpers
MAC_VERSION        ?= $(patsubst v%,%,$(shell git describe --tags --always --match 'v[0-9]*.[0-9]*.[0-9]*' 2>/dev/null))
MAC_SIMCAP_REPO    ?= https://github.com/bmcreations/simcap.git
MAC_SIMCAP_REF     ?= $(shell sed -n 's/^SIMCAP_REF_DEFAULT=//p' action/setup/setup.sh)
MAC_TEAM           ?= 2X56L589EV
MAC_NOTARY_PROFILE ?= loupe-notary
MAC_SIGN_ID         = $(shell security find-identity -v -p codesigning | awk '/Developer ID Application: .*\($(MAC_TEAM)\)/ { print $$2; exit }')
# The hardened runtime refuses the camera without it, for the app and for
# loupe, whose emulators may use a Mac camera.
MAC_ENTITLEMENTS    = mac/Config/Loupe.entitlements
# SUFeedURL and SUPublicEDKey. With no feed the updater never starts, so a
# build from source doesn't check for updates. The key is Handset's release
# key (generate_keys --account handset-release), the one whose private half
# is MAC_ED_KEY_FILE.
MAC_FEED_URL       ?=
MAC_ED_PUBLIC_KEY  ?= NwMCUdJkuXoSzZLRRuhWRT18fvPpny8L1azKCt1bQyE=
MAC_ED_KEY_FILE    ?= $(HOME)/.config/handset/sparkle-ed-key
MAC_RELEASE_URL     = https://github.com/bmcreations/loupe/releases
MAC_RELEASE_FEED    = $(MAC_RELEASE_URL)/latest/download/appcast.xml
MAC_RELEASE_DIR    ?= $(MAC_BUILD)/release
MAC_SPARKLE        = $(MAC_APP)/Contents/Frameworks/Sparkle.framework
MAC_SPARKLE_NESTED = $(MAC_SPARKLE)/Versions/B/XPCServices/Installer.xpc $(MAC_SPARKLE)/Versions/B/XPCServices/Downloader.xpc \
	$(MAC_SPARKLE)/Versions/B/Autoupdate $(MAC_SPARKLE)/Versions/B/Updater.app
MAC_SPARKLE_BIN    = $(MAC_DD)/SourcePackages/artifacts/sparkle/Sparkle/bin
MAC_SIGN           = codesign --force --options runtime --timestamp --sign $(MAC_SIGN_ID)
LSREGISTER         = /System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister

# LoupeKit's tests: migration, bin links and the update hold, each against a
# temporary home. Nothing here reads the real ~/Library. Then release-test.
mac-test:
	swift test --package-path mac/LoupeKit
	bash -n scripts/mac-agent-order-check.sh
	$(MAKE) release-test

# The release scripts check Sparkle signatures with the cryptography package.
# release-venv installs scripts/release-requirements.txt (exact versions,
# wheels with listed hashes only) into .build/release-venv from
# RELEASE_PYTHON_BASE, a python3 of 3.11 or later; nothing is installed
# outside it. RELEASE_PYTHON=<python3> uses that interpreter instead, once it
# imports cryptography.
RELEASE_PYTHON_BASE ?= python3
RELEASE_VENV        := .build/release-venv
RELEASE_VENV_PYTHON := $(CURDIR)/$(RELEASE_VENV)/bin/python3
RELEASE_PYTHON      ?= $(RELEASE_VENV_PYTHON)
release-venv: $(if $(filter $(RELEASE_VENV_PYTHON),$(RELEASE_PYTHON)),$(RELEASE_VENV)/installed)
	@'$(RELEASE_PYTHON)' -c 'from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey' 2>/dev/null || \
		{ echo "release-venv: $(RELEASE_PYTHON) cannot import cryptography (if that is the venv, remove $(RELEASE_VENV) and rerun)"; exit 2; }

$(RELEASE_VENV)/installed: scripts/release-requirements.txt
	@'$(RELEASE_PYTHON_BASE)' -c 'import sys; sys.exit(sys.version_info < (3, 11))' || \
		{ echo "release-venv: $(RELEASE_PYTHON_BASE) is older than Python 3.11 (set RELEASE_PYTHON_BASE)"; exit 2; }
	rm -rf $(RELEASE_VENV)
	'$(RELEASE_PYTHON_BASE)' -m venv $(RELEASE_VENV)
	$(RELEASE_VENV)/bin/python3 -m pip install --isolated --quiet --disable-pip-version-check --no-input \
		--require-hashes --only-binary :all: -r scripts/release-requirements.txt
	touch $@

# The release scripts' tests: release_pair.py, release-promote.sh and
# release-publish.sh against a stub gh and a throwaway key, with the
# cryptography package from release-venv. Nothing reads the release key or
# reaches GitHub. Runs on Linux too.
release-test: release-venv
	bash -n scripts/release-promote.sh
	bash -n scripts/release-publish.sh
	RELEASE_PYTHON='$(RELEASE_PYTHON)' '$(RELEASE_PYTHON)' -m unittest discover -s scripts/tests -p 'test_release*.py'

# A universal loupe from this tree (no cgo, so lipo joins two static
# binaries; lipo drops the linker's ad hoc signature, so it is signed again),
# the apksim helpers ad hoc signed, and simcap's source.
mac-helpers:
	rm -rf $(MAC_STAGE) && mkdir -p $(MAC_STAGE)
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build $(GOFLAGS) -ldflags "-s -w -X main.version=$(MAC_VERSION)" -o $(MAC_STAGE)/loupe-arm64 ./cmd/loupe
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build $(GOFLAGS) -ldflags "-s -w -X main.version=$(MAC_VERSION)" -o $(MAC_STAGE)/loupe-amd64 ./cmd/loupe
	lipo -create -output $(MAC_STAGE)/loupe $(MAC_STAGE)/loupe-arm64 $(MAC_STAGE)/loupe-amd64
	rm -f $(MAC_STAGE)/loupe-arm64 $(MAC_STAGE)/loupe-amd64
	codesign --force --identifier dev.bmcreations.loupe --sign - $(MAC_STAGE)/loupe
	$(MAKE) apksim APKSIM_OUT=$(MAC_STAGE) SIGN_ID=
	@test -n "$(MAC_SIMCAP_REF)" || { echo "mac-helpers: no SIMCAP_REF_DEFAULT in action/setup/setup.sh; set MAC_SIMCAP_REF"; exit 2; }
	git clone -q $(MAC_SIMCAP_REPO) $(MAC_STAGE)/simcap-src
	git -C $(MAC_STAGE)/simcap-src checkout -q --detach $(MAC_SIMCAP_REF)
	rm -rf $(MAC_STAGE)/simcap-src/.git $(MAC_STAGE)/simcap-src/.github

# An unsigned (ad hoc) Loupe.app at $(MAC_APP). It manages nothing until it
# runs from /Applications, so it is safe to open from here.
mac-app: mac-helpers
	cd mac && xcodegen generate --quiet
	xcodebuild -project mac/Loupe.xcodeproj -scheme Loupe -configuration Release -destination 'generic/platform=macOS' -derivedDataPath $(MAC_DD) -quiet \
		LOUPE_APP_VERSION='$(MAC_VERSION)' \
		LOUPE_FEED_URL='$(MAC_FEED_URL)' LOUPE_ED_PUBLIC_KEY='$(MAC_ED_PUBLIC_KEY)' build
	@# xcodebuild registers what it builds with LaunchServices; a stray copy
	@# could then be the Loupe.app that Handset opens by bundle id.
	-@$(LSREGISTER) -u $(MAC_DD)/Build/Products/Release/Loupe.app 2>/dev/null
	-@$(LSREGISTER) -u $(MAC_DD)/Build/Products/Release/Loupe.app/Contents/Frameworks/Sparkle.framework/Versions/B/Updater.app 2>/dev/null
	rm -rf $(MAC_APP) && cp -R $(MAC_DD)/Build/Products/Release/Loupe.app $(MAC_APP)
	cp $(MAC_STAGE)/loupe $(MAC_STAGE)/loupe-apksim-enc $(MAC_STAGE)/loupe-apksim-capture.dylib $(MAC_HELPERS)/
	mkdir -p $(MAC_APP)/Contents/Resources
	cp -R $(MAC_STAGE)/simcap-src $(MAC_APP)/Contents/Resources/simcap-src
	echo '$(MAC_SIMCAP_REF)' > $(MAC_APP)/Contents/Resources/simcap-version
	codesign --force --sign - $(MAC_APP)
	$(MAKE) mac-agent-check

# mac-agent-check runs loupe-agent the way launchd runs a BundleProgram:
# argv[0] relative to the bundle and a working directory of /, with HOME an
# empty directory. It must find the loupe beside it, and every flag it passes
# must be one that loupe defines: an unknown flag makes loupe exit 2 on every
# start. mac-agent-order-check.sh then checks it defers to a loupe already
# listening on either loopback family and starts once that one has gone.
mac-agent-check:
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; mkdir "$$tmp/home"; \
		out=$$(cd / && HOME="$$tmp/home" LOUPE_AGENT_DRY_RUN=1 bash -c 'exec -a Contents/Helpers/loupe-agent "$$0"' $(CURDIR)/$(MAC_HELPERS)/loupe-agent | tail -n 1); \
		test "$${out%% *}" -ef $(MAC_HELPERS)/loupe || { echo "mac-agent-check: expected the bundled loupe, got: $$out"; exit 1; }; \
		flags=$$($(MAC_HELPERS)/loupe -h 2>&1); \
		for f in $$(echo "$$out" | tr ' ' '\n' | sed -n 's/^-\([a-z-]*\).*/\1/p'); do \
			echo "$$flags" | grep -qE -- "^  -$$f( |$$)" || { echo "mac-agent-check: the bundled loupe has no -$$f"; exit 1; }; \
		done; \
		test -z "$$(ls -A "$$tmp/home")" || { echo "mac-agent-check: the dry run wrote under HOME"; exit 1; }
	@scripts/mac-agent-order-check.sh $(MAC_HELPERS)/loupe-agent
	@echo "mac-agent-check: ok"

# Signs one throwaway file first, so a key codesign can't use fails once with
# the fix instead of prompting for every file below.
mac-sign-preflight:
	@test -n "$(MAC_SIGN_ID)" || { echo "mac-signed: no Developer ID Application identity for team $(MAC_TEAM) in the keychain (set MAC_TEAM for another team)"; exit 2; }
	@f=$$(mktemp); cp /usr/bin/true "$$f"; \
		codesign --force --timestamp --sign $(MAC_SIGN_ID) "$$f" 2>/dev/null || { rm -f "$$f"; \
		echo "mac-signed: codesign can't use the Developer ID key without a prompt. Run once in your own terminal:"; \
		echo "  security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k '<login password>' ~/Library/Keychains/login.keychain-db"; \
		echo "or allow /usr/bin/codesign on the key's Access Control tab in Keychain Access, then rerun."; exit 2; }; rm -f "$$f"

# mac-signed: Developer ID signed, not notarized, at $(MAC_APP). Sparkle's
# nested code is signed inside out, as Sparkle's docs give it; Downloader.xpc
# keeps its entitlements.
mac-signed: mac-app mac-sign-preflight
	$(MAC_SIGN) --identifier dev.bmcreations.loupe --entitlements $(MAC_ENTITLEMENTS) $(MAC_HELPERS)/loupe
	$(MAC_SIGN) --identifier dev.bmcreations.loupe.agent $(MAC_HELPERS)/loupe-agent
	$(MAC_SIGN) --identifier dev.bmcreations.loupe.apksim-enc $(MAC_HELPERS)/loupe-apksim-enc
	$(MAC_SIGN) --identifier dev.bmcreations.loupe.apksim-capture $(MAC_HELPERS)/loupe-apksim-capture.dylib
	for c in $(MAC_SPARKLE_NESTED) $(MAC_SPARKLE); do \
		meta=; case $$c in *Downloader.xpc) meta=--preserve-metadata=entitlements;; esac; \
		$(MAC_SIGN) $$meta "$$c" || exit 1; \
	done
	$(MAC_SIGN) --entitlements $(MAC_ENTITLEMENTS) $(MAC_APP)
	codesign --verify --strict --deep $(MAC_APP)
	@find $(MAC_APP)/Contents/Helpers $(MAC_APP)/Contents/Frameworks -type f -perm +111 | while read -r f; do \
		codesign -dv "$$f" 2>&1 | grep -qx 'TeamIdentifier=$(MAC_TEAM)' || { echo "mac-signed: $$f isn't signed by $(MAC_TEAM)"; exit 1; }; \
		codesign -dv "$$f" 2>&1 | grep -q 'flags=.*runtime' || { echo "mac-signed: $$f lacks the hardened runtime"; exit 1; }; \
	done

# mac-zip: $(MAC_BUILD)/Loupe.zip, notarized and stapled.
mac-zip: mac-signed
	rm -f $(MAC_BUILD)/Loupe-notarize.zip $(MAC_BUILD)/Loupe.zip
	ditto -c -k --keepParent $(MAC_APP) $(MAC_BUILD)/Loupe-notarize.zip
	xcrun notarytool submit $(MAC_BUILD)/Loupe-notarize.zip --keychain-profile "$(MAC_NOTARY_PROFILE)" --wait
	xcrun stapler staple $(MAC_APP)
	rm -f $(MAC_BUILD)/Loupe-notarize.zip
	ditto -c -k --sequesterRsrc --keepParent $(MAC_APP) $(MAC_BUILD)/Loupe.zip
	spctl -a -vv -t exec $(MAC_APP)
	@echo "mac-zip: $(MAC_BUILD)/Loupe.zip"

# mac-appcast: $(MAC_RELEASE_DIR)/appcast.xml with this version's Loupe.zip
# on it, its enclosure at the vX.Y.Z release, signed with MAC_ED_KEY_FILE.
# generate_appcast keeps the items already in a seeded appcast.xml.
mac-appcast:
	@test -f "$(MAC_ED_KEY_FILE)" || { echo "mac-appcast: no private EdDSA key file at $(MAC_ED_KEY_FILE)"; exit 2; }
	@test -f $(MAC_RELEASE_DIR)/Loupe.zip || { echo "mac-appcast: no $(MAC_RELEASE_DIR)/Loupe.zip"; exit 2; }
	$(MAC_SPARKLE_BIN)/generate_appcast --ed-key-file "$(MAC_ED_KEY_FILE)" --maximum-versions 0 --maximum-deltas 0 \
		--download-url-prefix '$(MAC_RELEASE_URL)/download/v$(MAC_VERSION)/' -o $(MAC_RELEASE_DIR)/appcast.xml $(MAC_RELEASE_DIR)
	$(MAC_SPARKLE_BIN)/sign_update --ed-key-file "$(MAC_ED_KEY_FILE)" $(MAC_RELEASE_DIR)/appcast.xml
	$(MAC_SPARKLE_BIN)/sign_update --verify --ed-key-file "$(MAC_ED_KEY_FILE)" $(MAC_RELEASE_DIR)/appcast.xml

# mac-release: Loupe.zip and appcast.xml for the tagged version in
# MAC_RELEASE_DIR, ready for `make mac-publish`. Nothing is uploaded. The feed
# is seeded from the newest release that has Loupe.zip or appcast.xml, which
# must have both and pass scripts/release_pair.py's check; a tag that
# release.yml copied the previous pair to counts. With no such release it
# stops unless MAC_APPCAST names the previous feed or MAC_FIRST_FEED=1 says
# this version is the first.
MAC_APPCAST    ?=
MAC_FIRST_FEED ?=
MAC_REPO        = bmcreations/loupe
mac-release: release-venv
	@echo '$(MAC_VERSION)' | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+' || { echo "mac-release: check out a vX.Y.Z tag; MAC_VERSION is '$(MAC_VERSION)'"; exit 2; }
	@test -f "$(MAC_ED_KEY_FILE)" || { echo "mac-release: no private EdDSA key file at $(MAC_ED_KEY_FILE) (set MAC_ED_KEY_FILE)"; exit 2; }
	@test -z "$(MAC_APPCAST)" -o -f "$(MAC_APPCAST)" || { echo "mac-release: no appcast at $(MAC_APPCAST)"; exit 2; }
	@ioreg -n Root -d1 -a | plutil -extract IOConsoleLocked raw - 2>/dev/null | grep -qx true && { echo "mac-release: screen locked: unlock the Mac (a locked screen makes notarytool report the $(MAC_NOTARY_PROFILE) profile missing)"; exit 2; } || true
	@xcrun notarytool history --keychain-profile "$(MAC_NOTARY_PROFILE)" >/dev/null || { echo "mac-release: notarytool cannot use the $(MAC_NOTARY_PROFILE) keychain profile (see above)"; exit 2; }
	rm -rf $(MAC_RELEASE_DIR) && mkdir -p $(MAC_RELEASE_DIR)
	@if [ -n '$(MAC_APPCAST)' ]; then cp '$(MAC_APPCAST)' $(MAC_RELEASE_DIR)/appcast.xml; \
	else gh api 'repos/$(MAC_REPO)/releases?per_page=100' > $(MAC_BUILD)/seed-releases.json || exit 1; \
		seed=$$(jq -r '[.[] | select(.draft | not) | select(.prerelease | not) | select(any(.assets[]; .name == "appcast.xml" or .name == "Loupe.zip"))][0] // empty | "\(.tag_name) \([.assets[].name | select(. == "appcast.xml" or . == "Loupe.zip")] | length)"' $(MAC_BUILD)/seed-releases.json) || exit 1; \
		tag=$${seed% *}; \
		if [ -n "$$seed" ]; then \
			test "$${seed#* }" = 2 || { echo "mac-release: $$tag has only one of Loupe.zip and appcast.xml; not seeding the feed from half a pair"; exit 1; }; \
			echo "mac-release: adding $(MAC_VERSION) to $$tag's appcast.xml"; \
			gh release download "$$tag" -R $(MAC_REPO) -p Loupe.zip -p appcast.xml -D $(MAC_BUILD)/seed --clobber || exit 1; \
			'$(RELEASE_PYTHON)' scripts/release_pair.py check --zip $(MAC_BUILD)/seed/Loupe.zip --appcast $(MAC_BUILD)/seed/appcast.xml \
				--release-url '$(MAC_RELEASE_URL)' --feed '$(MAC_RELEASE_FEED)' --public-key '$(MAC_ED_PUBLIC_KEY)' \
				--releases $(MAC_BUILD)/seed-releases.json || { echo "mac-release: $$tag's pair fails the check above"; exit 1; }; \
			cp $(MAC_BUILD)/seed/appcast.xml $(MAC_RELEASE_DIR)/appcast.xml; \
		else test -n '$(MAC_FIRST_FEED)' || { echo "mac-release: no release of $(MAC_REPO) has an appcast.xml. Pass MAC_APPCAST=<previous appcast.xml>, or MAC_FIRST_FEED=1 if this is the first Loupe.app release"; exit 2; }; \
		fi; fi
	caffeinate -dimu $(MAKE) mac-zip MAC_FEED_URL=$(MAC_RELEASE_FEED)
	@for kv in CFBundleVersion=$(MAC_VERSION) SUFeedURL=$(MAC_RELEASE_FEED) SUPublicEDKey=$(MAC_ED_PUBLIC_KEY); do \
		got=$$(/usr/libexec/PlistBuddy -c "Print :$${kv%%=*}" $(MAC_APP)/Contents/Info.plist); \
		test "$$got" = "$${kv#*=}" || { echo "mac-release: $${kv%%=*} is '$$got', not '$${kv#*=}'"; exit 1; }; \
	done
	@test "$$($(MAC_HELPERS)/loupe version)" = '$(MAC_VERSION)' || { echo "mac-release: the bundled loupe doesn't report $(MAC_VERSION)"; exit 1; }
	cp $(MAC_BUILD)/Loupe.zip $(MAC_RELEASE_DIR)/Loupe.zip
	$(MAKE) mac-appcast
	@echo "mac-release: $(MAC_RELEASE_DIR)/Loupe.zip and $(MAC_RELEASE_DIR)/appcast.xml"

# mac-publish: checks the staged Loupe.zip and appcast.xml (version, feed,
# key, enclosure URL and length, signature), uploads the zip and then the
# appcast to the vX.Y.Z release, reads them back and marks the release the
# latest (scripts/release-publish.sh). The release may already be the latest
# with the previous pair that release.yml copied to it; that pair is
# replaced. Another release's files are never touched. GH names the gh to run.
GH ?= gh
mac-publish: release-venv
	@test -f $(MAC_RELEASE_DIR)/Loupe.zip -a -f $(MAC_RELEASE_DIR)/appcast.xml || { echo "mac-publish: run make mac-release first"; exit 2; }
	@TAG=v$(MAC_VERSION) VERSION=$(MAC_VERSION) REPO=$(MAC_REPO) DIR=$(MAC_RELEASE_DIR) GH='$(GH)' RELEASE_PYTHON='$(RELEASE_PYTHON)' \
		MAC_RELEASE_URL='$(MAC_RELEASE_URL)' MAC_RELEASE_FEED='$(MAC_RELEASE_FEED)' MAC_ED_PUBLIC_KEY='$(MAC_ED_PUBLIC_KEY)' \
		scripts/release-publish.sh

# release-facts: the feed and key every Loupe.app is built with, and the
# python3 that checks them (run release-venv first), as shell exports for
# scripts/release-promote.sh in release.yml.
release-facts:
	@echo "export MAC_RELEASE_URL='$(MAC_RELEASE_URL)' MAC_RELEASE_FEED='$(MAC_RELEASE_FEED)' MAC_ED_PUBLIC_KEY='$(MAC_ED_PUBLIC_KEY)' RELEASE_PYTHON='$(RELEASE_PYTHON)'"
