{
  outputs,
  inputs,
}:
rec {
  modifications =
    final: prev:
    let
      masterPkgs = import inputs.nixpkgs-master {
        system = final.stdenv.hostPlatform.system;
        config.allowUnfree = true;
      };
      # stablePkgs = import inputs.nixpkgs-stable {
      #   system = final.stdenv.hostPlatform.system;
      #   config.allowUnfree = true;
      # };
    in
    {
      # bleeding edge
      pi-coding-agent = masterPkgs.pi-coding-agent;
      # tailscale: 1.106.3 adds the hybrid ML-KEM-768 WireGuard handshake
      # (issue #3534). nixos-unstable has 1.104.7.
      # REMOVAL CONDITION: nixos-unstable has tailscale 1.106.3 or later.
      # Then delete this line.
      tailscale = masterPkgs.tailscale;
      # openscad-unstable: the CTest suite fails because opencsg cannot load
      # libGL after the move to Qt6. Bug: NixOS/nixpkgs#596414. Fix:
      # NixOS/nixpkgs#595136 (opencsg: fix runtime loading of libGL).
      # REMOVAL CONDITION: nixos-unstable contains nixpkgs commit 260b1b1
      # (NixOS/nixpkgs#595136). Then delete this line.
      openscad-unstable = masterPkgs.openscad-unstable;
      # discord 1.0.171 does not start: "Cannot find module
      # 'discord_desktop_core'". The new bootstrap loads local modules only
      # if build_info.json sets disableUpdater and localModulesRoot.
      # Bug: NixOS/nixpkgs#587050. Fix: NixOS/nixpkgs#596428 (discord: Fix
      # updater patch to align with the new updater).
      # REMOVAL CONDITION: nixos-unstable contains nixpkgs commit 7bdf9f8
      # (NixOS/nixpkgs#596428). Then delete this line.
      discord = masterPkgs.discord;
      # bitwarden-cli comes from nixos-unstable. The #1894 protection is the
      # activation hook in modules/programs/bitwarden.nix. To re-pin, uncomment
      # the nixpkgs-stable input in flake.nix and the stablePkgs binding above,
      # then add: bitwarden-cli = stablePkgs.bitwarden-cli;

      # packages not yet in nixpkgs; use local definitions
      # playwright-cli is cross-platform: on Linux it uses pkgs.chromium
      # (the user's daily-driver browser, closure already paid for); on
      # Darwin it uses pkgs.playwright-driver.browsers-chromium (the
      # playwright-pinned "Google Chrome for Testing" build, identity-
      # isolated from the user's Chrome.app).
      playwright-cli = final.callPackage ../pkgs/playwright-cli.nix { };

      # flate: offline Flux GitOps validator/renderer, not yet in nixpkgs
      # (issue #2990).
      flate = final.callPackage ../pkgs/flate.nix { };

      # twg: Atlassian Teamwork Graph CLI, prebuilt and unfree (issue #3195).
      twg = final.callPackage ../pkgs/twg.nix { };

      prism = final.callPackage ../pkgs/prism.nix { };

      # battery-monitor: Linux-only Go daemon (UPower + sysfs +
      # session-bus notifications). See pkgs/battery-monitor.nix and
      # modules/services/battery-monitor/DESIGN.md.
      battery-monitor =
        if final.stdenv.hostPlatform.isLinux then
          final.callPackage ../pkgs/battery-monitor.nix { }
        else
          null;

      # grafana-alloy: on Darwin only, drop the `netgo` build tag so the
      # binary links the cgo resolver instead of the pure-Go one. The
      # pure-Go resolver reads /etc/resolv.conf directly and ignores
      # macOS's per-interface "scoped" resolvers -- which is where
      # tailscale installs the `tailnet.internal` split-DNS route on
      # Darwin. With `netgo` in `tags`, the cgo resolver is compiled
      # OUT of the binary entirely, so `GODEBUG=netdns=cgo` (set on the
      # launchd daemon in modules/services/alloy/default.nix) has
      # nothing to switch to -- it's an inert flag without this
      # override. See issue #2694.
      #
      # `tags` is a Go build-flag list, not a vendoring input, so
      # removing `netgo` does not change `vendorHash`/`npmDepsHash` and
      # needs no re-hash. The Linux build is untouched: `prev` is
      # returned as-is there, so its `tags` still include `netgo`.
      #
      # Also on Darwin only: disable the test phase. The `checkPhase` link
      # step exhausts the macOS runner's disk when compiling the test suite.
      # The derivation hash changes from the `netgo` removal (no binary cache
      # hit), so every flake update rebuilds alloy and its full test suite
      # from source on the runner; the product binary builds fine but the
      # test binary link hits `errno=28` (ENOSPC, no space left on device).
      # See failed run: https://github.com/prismatic-koi/nixos-config/actions/runs/31683738928
      #
      # REMOVAL CONDITION: revisit if the `netgo` override is ever dropped.
      # Without the `netgo` change, `grafana-alloy` gets a binary cache hit
      # on Darwin, the test phase costs the runner nothing, and `doCheck = false`
      # becomes dead weight.
      grafana-alloy =
        if final.stdenv.hostPlatform.isDarwin then
          prev.grafana-alloy.overrideAttrs (oldAttrs: {
            tags = final.lib.remove "netgo" (oldAttrs.tags or [ ]);
            doCheck = false;
          })
        else
          prev.grafana-alloy;

      # hyprland: carry the upstream-suggested fix for the dropped
      # `SUPER + SUPER_L` release bind (quickshell:hide) in 0.57.1. A
      # modifier-only release bind returned PARTIAL from CBind::matches()
      # when another key was still held, and a release event can never
      # resolve PARTIAL, so quickshell widgets stayed visible.
      # Discussion: https://github.com/hyprwm/Hyprland/discussions/16878
      # Issue: https://github.com/prismatic-koi/nixos-config/issues/3451
      # Existing nixpkgs patches are kept. Linux only; Darwin has no Hyprland.
      #
      # REMOVAL CONDITION: an upstream Hyprland release that contains the
      # fix lands in flake.lock (nixpkgs hyprland version above 0.57.1 with
      # the fix). Then delete this override and the patch file.
      hyprland =
        if final.stdenv.hostPlatform.isLinux then
          prev.hyprland.overrideAttrs (oldAttrs: {
            patches = (oldAttrs.patches or [ ]) ++ [ ./patches/hyprland-modifier-release-bind.patch ];
          })
        else
          prev.hyprland;

      # qtwebengine: backport Chromium 53f6e70ecd590b8e44ae878910429cf7626a7085
      # ("[icu] Use ICU for Emoji properties if USING_SYSTEM_ICU", Chromium
      # bug 421834885, fixed in M142). Cause: nixpkgs builds qtwebengine 6.140
      # (Chromium 140) with QT_FEATURE_webengine_system_icu=ON, which defines
      # USING_SYSTEM_ICU. Blink then uses its built-in Emoji 11.0 table, which
      # lacks U+26A7, so the transgender flag ZWJ sequence splits into several
      # glyphs. The patch makes Blink use the system ICU instead.
      # Linux only; Darwin returns the package unchanged.
      #
      # REMOVAL CONDITION: nixpkgs qtwebengine is based on Chromium 142 or
      # later, or nixpkgs carries this patch. Then delete this override and
      # the patch file.
      # `overrideScope` drops `.override`, and python-packages.nix calls
      # `pkgs.qt6.override { python3 = ...; }`. The wrapper re-adds `.override`
      # and patches the set that it returns, so python packages such as
      # pyqt6-webengine get the patched qtwebengine too.
      qt6 =
        let
          patchQt6 =
            qt6Set:
            (qt6Set.overrideScope (
              _qfinal: qprev: {
                qtwebengine = qprev.qtwebengine.overrideAttrs (oldAttrs: {
                  patches = (oldAttrs.patches or [ ]) ++ [ ./patches/qtwebengine-system-icu-emoji.patch ];
                });
              }
            ))
            // {
              override = args: patchQt6 (qt6Set.override args);
            };
        in
        if final.stdenv.hostPlatform.isLinux then patchQt6 prev.qt6 else prev.qt6;

      _macronTypePkg =
        if final.stdenv.hostPlatform.isDarwin then final.callPackage ../pkgs/macron-type.nix { } else null;
      macron-type = if final.stdenv.hostPlatform.isDarwin then final._macronTypePkg.server else null;
      macron-send = if final.stdenv.hostPlatform.isDarwin then final._macronTypePkg.client else null;

    };
}
