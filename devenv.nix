{ config, pkgs, ... }:

{
  # https://devenv.sh/packages/
  packages = with pkgs; [
    git
    xcaddy
    golangci-lint
    jq
    playwright-test
  ];

  env = {
    PLAYWRIGHT_BROWSERS_PATH = "${pkgs.playwright.passthru.browsers}";
    PLAYWRIGHT_SKIP_VALIDATE_HOST_REQUIREMENTS = "true";
    PLAYWRIGHT_NODEJS_PATH = "${config.languages.javascript.package}/bin/node";
  };

  # https://devenv.sh/languages/
  languages.go = {
    enable = true;
    enableHardeningWorkaround = true;
  };
  languages.javascript = {
    enable = true;
    pnpm.enable = true;
  };

  tasks =
    let
      # NOTE we temporarily use `go tool templ` before nixpkgs updates go-templ to v0.3.1020
      templ = "go tool templ";
      pnpm = "${config.languages.javascript.pnpm.package}/bin/pnpm";
      golangci-lint = "${pkgs.golangci-lint}/bin/golangci-lint";
      node = "${pkgs.nodejs}/bin/node";
      hashwx = pkgs.callPackage ./nix/hashwx.nix { };
    in
    {
      # hashwx.wasm is embedded by the Go verifier and bundled by Vite together with its wasm2js fallback.
      "wasm:build".exec = ''
        mkdir -p internal/hashwx/dist
        install -m 644 ${hashwx}/hashwx.wasm ${hashwx}/hashwx.mjs \
          ${hashwx}/LICENSE ${hashwx}/COPYING ${hashwx}/NOTICE internal/hashwx/dist/
      '';

      "js:install" = {
        exec = ''
          cd web
          ${pnpm} install
        '';
      };
      "js:bundle" = {
        exec = ''
          cd web
          ${pnpm} run build
        '';
        after = [
          "js:install"
          "js:icu"
          "wasm:build"
        ];
      };
      "go:codegen".exec = "${templ} generate";
      "js:icu" = {
        exec = ''
          cd web/js
          mkdir -p icu
          ${node} convert.js ../../translations icu/compiled.mjs
        '';
        after = [ "js:install" ];
      };
      "dist:clean".exec = "rm -rf ./web/dist ./internal/hashwx/dist";
      "dist:build".after = [
        "js:bundle"
        "go:codegen"
      ];
      "go:lint" = {
        exec = "${golangci-lint} run";
        after = [
          "go:codegen"
          "wasm:build"
        ];
      };
      "test:go" = {
        exec = "go test ./...";
        after = [
          "dist:build"
        ];
      };
      "test:playwright" = {
        exec = ''
          cd web
          ${pnpm} exec playwright test
        '';
        after = [
          "dist:build"
        ];
      };
    };

  # tasks = {
  #   "myproj:setup".exec = "mytool build";
  #   "devenv:enterShell".after = [ "myproj:setup" ];
  # };

  # https://devenv.sh/scripts/
  scripts.validate-playwright.exec =
    let
      pnpm = "${config.languages.javascript.pnpm.package}/bin/pnpm";
      jq = "${pkgs.jq}/bin/jq";
    in
    /* bash */
    ''
      playwrightNpmVersion="$(
        cd web
        ${pnpm} list @playwright/test --depth 0 --json \
          | ${jq} -r '.[0].devDependencies["@playwright/test"].version'
      )"
      echo "❄️ Playwright nix version: ${pkgs.playwright-test.version}"
      echo "📦 Playwright npm version: $playwrightNpmVersion"

      if [ "${pkgs.playwright-test.version}" != "$playwrightNpmVersion" ]; then
          echo "❌ Playwright versions in nix (in devenv.yaml) and npm (in package.json) are not the same! Please adapt the configuration."
      else
          echo "✅ Playwright versions in nix and npm are the same"
      fi

      echo
      env | grep ^PLAYWRIGHT
    '';

  enterShell = ''
    validate-playwright
  '';

  # https://devenv.sh/git-hooks/
  # git-hooks.hooks.shellcheck.enable = true;

  # See full reference at https://devenv.sh/reference/options/
}
