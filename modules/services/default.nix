{ pkgs, lib, ... }:
{
  imports = [
    ./alloy
    ./battery-monitor.nix
    ./blocky.nix
    ./flake-update-notifier.nix
    ./greetd.nix
    ./mpd.nix
    ./pipewire.nix
    ./polkit.nix
    ./power-profiles-daemon.nix
    ./printer.nix
    ./prism-exporter
    ./syncthing
    ./udiskie.nix
  ];
  config = lib.mkIf pkgs.stdenv.hostPlatform.isLinux {
    # default service configuration, things that don't need their own module

    # Enable the OpenSSH daemon.
    services.openssh.enable = true;
    # Do not add an RSA host key. Keep ed25519 for clients that do not
    # support the ML-DSA hybrid key.
    services.openssh.hostKeys = [
      {
        type = "ed25519";
        path = "/etc/ssh/ssh_host_ed25519_key";
      }
      {
        type = "mldsa44-ed25519";
        path = "/etc/ssh/ssh_host_mldsa44_ed25519_key";
      }
    ];
  };
}
