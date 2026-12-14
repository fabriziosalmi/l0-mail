# l0-mail developer Makefile.

VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS     := -s -w -X main.Version=$(VERSION)
INSTALL_BIN := $(HOME)/.local/bin/l0-mail
AGENT       := io.github.fabriziosalmi.l0-mail.sync
AGENT_PLIST := $(HOME)/Library/LaunchAgents/$(AGENT).plist
APP         := build/l0-mail.app
INSTALL_APP := $(HOME)/Applications/l0-mail.app
# A Developer ID gives the bundle a named developer; without one the bundle
# is signed ad hoc and Login Items still says "unidentified developer".
SIGN_IDENTITY  ?= $(shell security find-identity -v -p codesigning | grep -q '"Developer ID Application' && echo 'Developer ID Application' || echo -)
NOTARY_PROFILE ?= l0-notary
ICON_SIZES  := 16 32 128 256 512
SKILL_LINK  := $(HOME)/.claude/skills/l0-mail

.PHONY: build test vet app notarize install install-notarized install-agent uninstall-agent install-skill clean

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o l0-mail .
	@# Unsigned binaries spawned by signed apps (Claude Desktop) get killed
	@# on recent macOS; an ad-hoc signature is enough.
	codesign -s - -f l0-mail

test: vet
	go test -race -count=1 ./...

vet:
	go vet ./...

# l0-mail.app: the binary, Info.plist and an icon rendered from
# contrib/macos/icon.svg, signed with hardened runtime and a timestamp (both
# required by the notary).
app: build
	@command -v magick >/dev/null || { echo "make app needs ImageMagick: brew install imagemagick"; exit 1; }
	rm -rf $(APP) build/AppIcon.iconset
	mkdir -p $(APP)/Contents/MacOS $(APP)/Contents/Resources build/AppIcon.iconset
	sed 's|__VERSION__|$(VERSION)|g' contrib/macos/Info.plist > $(APP)/Contents/Info.plist
	plutil -lint $(APP)/Contents/Info.plist
	for s in $(ICON_SIZES); do \
	  magick -background none -density 384 contrib/macos/icon.svg -resize $${s}x$${s} build/AppIcon.iconset/icon_$${s}x$${s}.png && \
	  magick -background none -density 384 contrib/macos/icon.svg -resize $$(($$s*2))x$$(($$s*2)) build/AppIcon.iconset/icon_$${s}x$${s}@2x.png || exit 1; \
	done
	iconutil -c icns -o $(APP)/Contents/Resources/AppIcon.icns build/AppIcon.iconset
	cp l0-mail $(APP)/Contents/MacOS/l0-mail
	codesign --force --sign "$(SIGN_IDENTITY)" \
	  $(if $(filter -,$(SIGN_IDENTITY)),,--options runtime --timestamp) $(APP)
	codesign --verify --strict --deep --verbose=2 $(APP)

# Notarize and staple build/l0-mail.app with a notarytool keychain profile
# (`xcrun notarytool store-credentials`), then require Gatekeeper to accept it
# as notarized.
notarize: app
	ditto -c -k --keepParent $(APP) build/l0-mail-notarize.zip
	xcrun notarytool submit build/l0-mail-notarize.zip --keychain-profile "$(NOTARY_PROFILE)" \
	  --wait --timeout 30m --output-format json > build/notary-result.json
	@status=$$(plutil -extract status raw -o - build/notary-result.json); echo "notary status: $$status"; \
	if [ "$$status" != Accepted ]; then \
	  xcrun notarytool log $$(plutil -extract id raw -o - build/notary-result.json) --keychain-profile "$(NOTARY_PROFILE)"; exit 1; \
	fi
	xcrun stapler staple $(APP)
	xcrun stapler validate $(APP)
	spctl --assess --type execute -vv $(APP) 2>&1 | tee /dev/stderr | grep -q 'source=Notarized Developer ID'

# Swap the whole bundle by rename (overwriting the binary of a running MCP
# server in place can get it killed by code signing checks), then point
# ~/.local/bin/l0-mail at the binary inside it.
define install_app
	mkdir -p $(dir $(INSTALL_APP)) $(dir $(INSTALL_BIN))
	rm -rf $(INSTALL_APP).new $(INSTALL_APP).old
	ditto $(APP) $(INSTALL_APP).new
	if [ -e $(INSTALL_APP) ]; then mv $(INSTALL_APP) $(INSTALL_APP).old; fi
	mv $(INSTALL_APP).new $(INSTALL_APP)
	rm -rf $(INSTALL_APP).old
	ln -sfn $(INSTALL_APP)/Contents/MacOS/l0-mail $(INSTALL_BIN).new
	mv -f $(INSTALL_BIN).new $(INSTALL_BIN)
	codesign --verify --strict --verbose=2 $(INSTALL_APP)
endef

install: app
	$(install_app)

install-notarized: notarize
	$(install_app)

# Daily `l0-mail sync` at 07:30 (contrib/launchd). Needs `make install` (or
# install-notarized) first: the job runs the binary inside l0-mail.app.
install-agent:
	mkdir -p $(HOME)/.local/state/l0-mail $(dir $(AGENT_PLIST))
	sed 's|__HOME__|$(HOME)|g' contrib/launchd/$(AGENT).plist > $(AGENT_PLIST)
	plutil -lint $(AGENT_PLIST)
	launchctl bootout gui/$$(id -u)/$(AGENT) 2>/dev/null || true
	launchctl bootstrap gui/$$(id -u) $(AGENT_PLIST)
	launchctl print gui/$$(id -u)/$(AGENT) | grep -E 'state|path'

uninstall-agent:
	launchctl bootout gui/$$(id -u)/$(AGENT) 2>/dev/null || true
	rm -f $(AGENT_PLIST)

# Link skills/l0-mail into Claude Code's user skills, so every session knows how
# to use the tools. The link follows the repo: a pull updates the skill.
install-skill:
	mkdir -p $(dir $(SKILL_LINK))
	ln -sfn $(CURDIR)/skills/l0-mail $(SKILL_LINK)
	test -f $(SKILL_LINK)/SKILL.md

clean:
	rm -rf l0-mail build
