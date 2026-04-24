{
  description = "Scaleway Cloud Controller Manager";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = nixpkgs.legacyPackages.${system};
      in {
        devShells.default = pkgs.mkShell {
          packages = with pkgs; [
            go_1_25
            golangci-lint
            gnumake
            git
            gh
            kubectl
            kind
            delve   # go debugger
	    fish
          ];

          shellHook = ''
            echo "scaleway-cloud-controller-manager dev shell"
            echo "  go:            $(go version)"
            echo "  golangci-lint: $(golangci-lint version --short 2>/dev/null)"
	    exec fish
          '';
        };
      }
    );
}
