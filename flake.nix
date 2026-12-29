{
  description = "Remote shell for people and agents that survives a lost connection";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
  outputs = { self, nixpkgs }:
    let
      each = f: nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ]
        (system: f nixpkgs.legacyPackages.${system});
    in {
      packages = each (pkgs: rec {
        default = axs;
        axs = pkgs.buildGo127Module {
          pname = "axs";
          version = self.shortRev or "dev";
          src = pkgs.lib.fileset.toSource {
            root = ./.;
            fileset = pkgs.lib.fileset.unions [ ./go.mod ./go.sum ./cmd ./internal ./conformance ];
          };
          vendorHash = "sha256-49HB5BF2CBcozgif9H1DsB5Kiy6HPs2iOfREejaMtIk="; # changes with go.sum; the error message shows the new one
          subPackages = [ "cmd/axs" ];
          env.CGO_ENABLED = 0; # axs up copies this program to machines without Nix
          ldflags = [ "-s" "-w" "-X main.Releases=https://github.com/Lab86-io/axs/releases/latest/download" ];
          doCheck = false; # the tests open network connections; CI runs them
          nativeBuildInputs = [ pkgs.installShellFiles ];
          postInstall = pkgs.lib.optionalString (pkgs.stdenv.buildPlatform.canExecute pkgs.stdenv.hostPlatform) ''
            installShellCompletion --cmd axs --bash <($out/bin/axs completion bash) \
              --zsh <($out/bin/axs completion zsh) --fish <($out/bin/axs completion fish)
          '';
          meta = {
            homepage = "https://github.com/Lab86-io/axs";
            license = pkgs.lib.licenses.mit;
            mainProgram = "axs";
          };
        };
      });
    };
}
