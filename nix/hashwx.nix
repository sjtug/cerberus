{
  stdenv,
  fetchFromGitHub,
  emscripten,
  cmake,
  binaryen,
  nodejs,
  wabt,
}:

stdenv.mkDerivation (finalAttrs: {
  pname = "hashwx-wasm";
  version = "1.0.0";

  src = fetchFromGitHub {
    owner = "tevador";
    repo = "hashwx";
    rev = "74b567a31276a4c5d7cb232a5b7639467f49f961";
    hash = "sha256-NcpQ/0mVwn1gd43twju9LJ3+DVi5zaapSJYYVGBWglQ=";
  };

  nativeBuildInputs = [
    emscripten
    cmake
    binaryen
    nodejs
    wabt
  ];

  dontUseCmakeConfigure = true;

  configurePhase = ''
    runHook preConfigure
    export HOME="$TMPDIR" EM_CACHE="$TMPDIR/emcache"
    # The 16 MiB default is far more than a context needs; keep server-side
    # instances small.
    emcmake cmake -B build -DCMAKE_BUILD_TYPE=Release \
      -DCMAKE_EXE_LINKER_FLAGS="-sINITIAL_MEMORY=1MB -sSTACK_SIZE=64KB"
    runHook postConfigure
  '';

  buildPhase = ''
    runHook preBuild
    cmake --build build --target hashwx -j "$NIX_BUILD_CORES"
    wasm-validate build/hashwx.wasm \
      --disable-mutable-globals \
      --disable-saturating-float-to-int \
      --disable-sign-extension \
      --disable-multi-value \
      --disable-bulk-memory \
      --disable-reference-types \
      --disable-simd

    # JS fallback for browsers without WebAssembly. wasm2js returns i64 as two
    # halves and imports setTempRet0 from 'env' to pass the high word.
    wasm2js -O2 build/hashwx.wasm -o hashwx.mjs
    substituteInPlace hashwx.mjs --replace-fail \
      "import * as env from 'env';" \
      "let tempRet0 = 0; const env = { setTempRet0: (v) => { tempRet0 = v; } }; export const getTempRet0 = () => tempRet0;"
    runHook postBuild
  '';

  installPhase = ''
    runHook preInstall
    mkdir -p "$out"
    cp build/hashwx.wasm hashwx.mjs LICENSE "$out/"
    # LGPL-3.0 supplements the GPL-3.0, so copies must ship with both texts.
    install -m 644 ${./gpl-3.0.txt} "$out/COPYING"
    cat > "$out/NOTICE" <<EOF
    hashwx.wasm and hashwx.mjs are built from HashWX:
      Copyright (c) 2020-2026 tevador <tevador@gmail.com>
      Licensed under the GNU Lesser General Public License v3.0 or later;
      see LICENSE (LGPL-3.0) and COPYING (GPL-3.0).
      Source: https://github.com/tevador/hashwx/tree/${finalAttrs.src.rev}
      Built by nix/hashwx.nix in https://github.com/sjtug/cerberus

    hashwx.mjs is generated from hashwx.wasm by Binaryen's wasm2js, with its
    'env' import replaced by a local shim.
    EOF
    runHook postInstall
  '';
})
