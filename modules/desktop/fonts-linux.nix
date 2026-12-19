{
  pkgs,
  ...
}:
{
  fonts = {
    fontDir.enable = true;
    packages = [
      pkgs.noto-fonts
      pkgs.noto-fonts-color-emoji
      pkgs.nerd-fonts.jetbrains-mono
    ];
    fontconfig = {
      enable = true;
      defaultFonts = {
        serif = [
          "Noto Sans"
          "Noto Color Emoji"
          "JetBrainsMono Nerd Font"
        ];
        sansSerif = [
          "Noto Sans"
          "Noto Color Emoji"
          "JetBrainsMono Nerd Font"
        ];
        monospace = [ "JetBrainsMono Nerd Font" ];
        emoji = [ "Noto Color Emoji" ];
      };
    };
  };
}
