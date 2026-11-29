{
  config,
  pkgs,
  lib,
  ...
}:
let
  username = config.nx.username;
  isDarwin = pkgs.stdenv.hostPlatform.isDarwin;
in
{
  options = {
    nx.programs.auth0-cli.enable = lib.mkEnableOption "enables Auth0 CLI (auth0), Darwin only";
  };
  config = lib.mkIf (config.nx.programs.auth0-cli.enable && isDarwin) {
    home-manager.users.${username}.home = {
      packages = [ pkgs.auth0-cli ];
      sessionVariables.AUTH0_CLI_ANALYTICS = "false";
    };
  };
}
