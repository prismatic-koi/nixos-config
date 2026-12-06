# Builds the greasemonkey scripts (nx.programs.greasemonkey.scripts) into an
# unpacked Chrome extension (Manifest V3). See README.md for the load step.
{
  config,
  pkgs,
  lib,
  ...
}:
let
  cfg = config.nx.programs.greasemonkeyChromeExtension;
  scripts = config.nx.programs.greasemonkey.scripts;
  prefix = "greasemonkey-chrome-extension";

  # Settings that a metadata block cannot express. The keys are script
  # store names.
  overrides = {
    # These scripts read page JavaScript (el.hass) or replace page
    # prototypes (XMLHttpRequest, Image, setAttribute). The isolated world
    # cannot do this. The other scripts stay in the isolated world, where
    # the page CSP does not apply to their cross-origin fetch calls.
    "home-assistant-theme.js".world = "MAIN";
    "humane-instagram.js".world = "MAIN";
    "url_rewriter.js".world = "MAIN";
    # nix-pr-tracker.js. Chrome does not accept a regex @include. This
    # pattern matches the same pull request pages as the regex.
    "reddit_custom_footernix-pr-tracker.js".matches = [ "*://github.com/*/*/pull/*" ];
  };

  mappableKeys = [
    "match"
    "include"
    "exclude"
    "run-at"
  ];
  informationalKeys = [
    "name"
    "namespace"
    "version"
    "description"
    "author"
    "grant"
  ];

  runAtValues = {
    document-start = "document_start";
    document-end = "document_end";
    document-idle = "document_idle";
  };

  fail = name: msg: throw "${prefix}: script ${name}: ${msg}";

  # A valid Chrome match pattern. Other @exclude values become globs.
  isMatchPattern =
    p: p == "<all_urls>" || builtins.match "(\\*|https?|wss?|file|ftp)://[^/]*/.*" p != null;
  isRegex = p: builtins.match "/.*/" p != null;
  # Chrome cannot inject into these URLs.
  isBrowserInternal = p: builtins.match ".*qute:.*" p != null || lib.hasPrefix "about:" p;

  metadataOf =
    drv:
    let
      lines = lib.splitString "\n" (drv.userscriptHeader or drv.text);
      step =
        acc: line:
        if acc.done then
          acc
        else if
          builtins.match "[[:space:]]*//[[:space:]]*==[Uu]ser[Ss]cript==[[:space:]]*" line != null
        then
          acc // { inBlock = true; }
        else if
          builtins.match "[[:space:]]*//[[:space:]]*==/[Uu]ser[Ss]cript==[[:space:]]*" line != null
        then
          acc // { done = true; }
        else if acc.inBlock then
          acc // { lines = acc.lines ++ [ line ]; }
        else
          acc;
      block = builtins.foldl' step {
        inBlock = false;
        done = false;
        lines = [ ];
      } lines;
      parseLine =
        line:
        let
          m = builtins.match "[[:space:]]*//[[:space:]]*@([^[:space:]]+)([[:space:]]+(.*[^[:space:]]))?[[:space:]]*" line;
        in
        if m == null then
          null
        else
          {
            key = builtins.elemAt m 0;
            value = builtins.elemAt m 2;
          };
    in
    if !block.done then
      fail drv.name "no ==UserScript== metadata block"
    else
      builtins.filter (e: e != null) (map parseLine block.lines);

  # Returns null for a script that has only browser-internal patterns.
  contentScriptFor =
    drv:
    let
      name = drv.name;
      meta = metadataOf drv;
      override = overrides.${name} or { };
      values = key: map (e: e.value) (builtins.filter (e: e.key == key) meta);

      badKeys = builtins.filter (k: !(builtins.elem k (mappableKeys ++ informationalKeys))) (
        map (e: e.key) meta
      );

      matchValues = values "match";
      includeValues = values "include";
      patterns = matchValues ++ includeValues;
      external = builtins.filter (p: !isBrowserInternal p) patterns;
      externalMatches = builtins.filter (p: !isBrowserInternal p) matchValues;
      externalIncludes = builtins.filter (p: !isBrowserInternal p) includeValues;
      regexIncludes = builtins.filter isRegex externalIncludes;
      globIncludes = builtins.filter (p: p != "*" && !isRegex p) externalIncludes;
      badMatches = builtins.filter (p: !isMatchPattern p) externalMatches;

      derived =
        if globIncludes != [ ] then
          {
            matches = [ "<all_urls>" ];
            include_globs = globIncludes;
          }
        else
          {
            matches = externalMatches ++ lib.optional (builtins.elem "*" externalIncludes) "<all_urls>";
          };
      targets = if override ? matches then { inherit (override) matches; } else derived;

      excludes = values "exclude";
      excludeMatches = builtins.filter isMatchPattern excludes;
      excludeGlobs = builtins.filter (p: !isMatchPattern p) excludes;

      runAts = values "run-at";
      runAt =
        if runAts == [ ] then
          "document_end"
        else if builtins.length runAts > 1 then
          fail name "more than one @run-at"
        else
          runAtValues.${builtins.head runAts}
          or (fail name "@run-at ${builtins.head runAts} has no Chrome run_at value");
    in
    if badKeys != [ ] then
      fail name "metadata key @${builtins.head badKeys} has no mapping to the Chrome manifest"
    else if patterns == [ ] then
      fail name "no @match or @include"
    else if external == [ ] then
      null
    else if !(override ? matches) && regexIncludes != [ ] then
      fail name "@include ${builtins.head regexIncludes} is a regex, which Chrome does not accept. Add a matches override"
    else if !(override ? matches) && badMatches != [ ] then
      fail name "@match ${builtins.head badMatches} is not a Chrome match pattern"
    else if !(override ? matches) && globIncludes != [ ] && externalMatches != [ ] then
      fail name "@match and a glob @include together have no equivalent in the Chrome manifest"
    else
      targets
      // lib.optionalAttrs (excludeMatches != [ ]) { exclude_matches = excludeMatches; }
      // lib.optionalAttrs (excludeGlobs != [ ]) { exclude_globs = excludeGlobs; }
      // {
        js = [ "scripts/${name}" ];
        run_at = runAt;
        world = override.world or "ISOLATED";
        # qutebrowser also runs the scripts in frames.
        all_frames = true;
      };

  included = builtins.filter (s: s.entry != null) (
    map (drv: {
      inherit drv;
      entry = contentScriptFor drv;
    }) scripts
  );
  includedNames = map (s: s.drv.name) included;
  staleOverrides = builtins.filter (n: !(builtins.elem n includedNames)) (
    builtins.attrNames overrides
  );

  manifest = {
    manifest_version = 3;
    name = "Greasemonkey scripts (nixos-config)";
    version = "1.0";
    description = "The qutebrowser greasemonkey scripts from nixos-config.";
    content_scripts = map (s: s.entry) included;
  };

  # Each script gets its own function scope. Thus top-level declarations of
  # two scripts in one world do not collide, and the GM functions are not
  # globals of the page in the MAIN world.
  wrapperHead = pkgs.writeText "wrapper-head.js" ''
    (function () {
      function GM_addStyle(css) {
        const style = document.createElement("style");
        style.textContent = css;
        const parent = document.head || document.documentElement;
        if (parent) {
          parent.appendChild(style);
        } else {
          new MutationObserver((_, observer) => {
            if (document.documentElement) {
              observer.disconnect();
              document.documentElement.appendChild(style);
            }
          }).observe(document, { childList: true });
        }
        return style;
      }
      function GM_log(...args) {
        console.log(...args);
      }
      (function () {
  '';
  wrapperTail = pkgs.writeText "wrapper-tail.js" ''

      })();
    })();
  '';

  extension = pkgs.runCommand prefix { } ''
    mkdir -p $out/scripts
    cp ${pkgs.writeText "manifest.json" (builtins.toJSON manifest)} $out/manifest.json
    ${lib.concatMapStrings (s: ''
      cat ${wrapperHead} ${s.drv} ${wrapperTail} > $out/scripts/${lib.escapeShellArg s.drv.name}
    '') included}
  '';
in
{
  options.nx.programs.greasemonkeyChromeExtension = {
    enable = lib.mkEnableOption "the greasemonkey scripts as an unpacked Chrome extension";
    package = lib.mkOption {
      type = lib.types.package;
      readOnly = true;
      internal = true;
      default =
        if staleOverrides != [ ] then
          throw "${prefix}: override ${builtins.head staleOverrides} names no script in the extension"
        else
          extension;
      description = "The unpacked extension directory.";
    };
  };

  config = lib.mkIf cfg.enable {
    home-manager.users.${config.nx.username} =
      { config, lib, ... }:
      let
        dir = "${config.xdg.dataHome}/${prefix}";
      in
      {
        # Chrome does not run a content script file that is a symlink, so
        # home.file links do not work. Copy the files on each switch. The
        # path does not change, so Chrome keeps the extension.
        home.activation.greasemonkeyChromeExtension = lib.hm.dag.entryAfter [ "writeBoundary" ] ''
          run rm -rf ${lib.escapeShellArg dir}
          run mkdir -p ${lib.escapeShellArg (dirOf dir)}
          run ${pkgs.coreutils}/bin/cp -R --no-preserve=mode,ownership ${cfg.package} ${lib.escapeShellArg dir}
        '';
      };
  };
}
