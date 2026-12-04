{
  config,
  lib,
  pkgs,
  inputs,
  isLinux,
  ...
}:
let
  username = config.nx.username;
  homeDir = config.home-manager.users.${username}.home.homeDirectory;
in
{
  # Import sops modules - NixOS module for Linux only (Darwin uses home-manager sops module)
  imports = lib.optionals isLinux [ inputs.sops-nix.nixosModules.sops ];

  options = {
    nx.system.sops.enable = lib.mkEnableOption "Enable sops module" // {
      default = true;
    };
    nx.system.sops.ageKeys.enable = lib.mkEnableOption "Add Age encryption keys to machine" // {
      default = false;
    };
  };

  config = lib.mkIf config.nx.system.sops.enable (
    lib.mkMerge [
      # Darwin: disable system-level sops, set a dummy keyFile to satisfy assertions
      (lib.mkIf pkgs.stdenv.hostPlatform.isDarwin {
        sops.age.keyFile = lib.mkForce "${homeDir}/.config/sops/age/keys.txt";
      })

      # NixOS system-level sops configuration
      (lib.mkIf pkgs.stdenv.hostPlatform.isLinux {
        # general sops module options
        sops.age = {
          # Use the /persist path. sops-nix decrypts in the initrd activation.
          # At that time, /persist is mounted, but the impermanence bind mount
          # of /var/lib/sops-nix is not.
          keyFile = "/persist/system/var/lib/sops-nix/key.txt";
          # Keep this empty list. If the option is not set, sops-nix adds
          # the OpenSSH ed25519 host keys, because openssh is enabled.
          sshKeyPaths = [ ];
        };
        # Keep this empty list. If the option is not set, sops-nix imports
        # the OpenSSH RSA host keys as GPG keys. No secret uses GPG.
        sops.gnupg.sshKeyPaths = [ ];
        sops.secrets =
          let
            sopsFile = ./secrets/age.sops.yaml;
          in
          {
            "age/personal" = {
              owner = username;
              mode = "0600";
              path = "${homeDir}/.config/sops/age/keys.txt";
              sopsFile = sopsFile;
            };
          };
        system.activationScripts.homeAgeKeysFolderPermissions = ''
          mkdir -p ${homeDir}/.config/sops/age
          chown ${username}:users ${homeDir}/.config/sops/age
        '';
        environment.sessionVariables = {
          SOPS_AGE_KEY_FILE = "${homeDir}/.config/sops/age/keys.txt";
        };
      })

      # Darwin home-manager sops configuration
      (lib.mkIf pkgs.stdenv.hostPlatform.isDarwin {
        home-manager.users.${username} = {
          imports = [
            inputs.sops-nix.homeManagerModules.sops
          ];

          sops.age = {
            keyFile = "${homeDir}/.config/sops/age/keys.txt";
            sshKeyPaths = [ ];
          };
        };
      })

      # Common configuration for both platforms
      {
        home-manager.users.${username}.home.sessionVariables = {
          SOPS_AGE_KEY_FILE = "${homeDir}/.config/sops/age/keys.txt";
        };
      }
    ]
  );
}
