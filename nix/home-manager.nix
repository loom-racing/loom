# Home Manager module: the loom daemon as a user service, optionally with a
# Nix-managed config.toml.
#
#   imports = [ inputs.loom.homeManagerModules.default ];
#   services.loom.enable = true;
#
# Without `settings` the config is edited in the web UI (Config page). With
# `settings` it is written by Nix and the Config page is read-only;
# calibrations and route profiles stay editable either way.
self:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.loom;
  toml = pkgs.formats.toml { };
in
{
  options.services.loom = {
    enable = lib.mkEnableOption "the loom sim-rig hub daemon";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      defaultText = lib.literalExpression "loom.packages.\${system}.default";
      description = "The loom package.";
    };

    plugins = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      example = lib.literalExpression "[ loom.packages.\${system}.example-plugin ]";
      description = "Plugin packages, linked into ~/.local/share/loom/plugins.";
    };

    settings = lib.mkOption {
      type = lib.types.nullOr toml.type;
      default = null;
      example = lib.literalExpression ''
        {
          web.listen = "127.0.0.1:8420";
          can = [ { name = "rig"; interface = "can0"; } ];
          module = [
            { type = "beamng.outgauge"; }
            {
              type = "can.encoder";
              name = "rx8-cluster";
              options = { port = "rig"; definition = "rx8"; period = "20ms"; };
            }
          ];
        }
      '';
      description = ''
        Contents of ~/.config/loom/config.toml (see `loom default-config`).
        null leaves the file to the web UI.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    home.packages = [ cfg.package ];

    xdg.dataFile."loom/plugins" = lib.mkIf (cfg.plugins != [ ]) {
      source = "${pkgs.symlinkJoin { name = "loom-plugins"; paths = cfg.plugins; }}/bin";
      recursive = true;
    };

    xdg.configFile."loom/config.toml" = lib.mkIf (cfg.settings != null) {
      source = toml.generate "loom-config.toml" cfg.settings;
    };

    systemd.user.services.loom = {
      Unit = {
        Description = "loom sim-rig hub";
        After = [ "graphical-session.target" ];
        X-Restart-Triggers = lib.optional (cfg.settings != null)
          config.xdg.configFile."loom/config.toml".source;
      };
      Service = {
        ExecStart = "${cfg.package}/bin/loom daemon";
        Restart = "on-failure";
        RestartSec = 2;
      };
      Install.WantedBy = [ "default.target" ];
    };
  };
}
