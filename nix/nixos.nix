# NixOS module: system-level setup for loom (CAN interfaces, uinput access)
# and optionally the per-user daemon.
#
#   inputs.loom.url = "github:loom-racing/loom";
#   imports = [ inputs.loom.nixosModules.default ];
#   services.loom = {
#     enable = true;
#     users = [ "me" ];     # may create virtual joysticks
#     can.virtual = true;   # vcan0 for development
#   };
self:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.loom;
  ip = "${pkgs.iproute2}/bin/ip";
  pluginPath = pkgs.symlinkJoin { name = "loom-plugins"; paths = cfg.plugins; };
in
{
  options.services.loom = {
    enable = lib.mkEnableOption "loom sim-rig hub (CAN and uinput setup)";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      defaultText = lib.literalExpression "loom.packages.\${system}.default";
      description = "The loom package.";
    };

    users = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = "Users allowed to create virtual joysticks (added to the uinput group).";
    };

    plugins = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      example = lib.literalExpression "[ loom.packages.\${system}.example-plugin ]";
      description = ''
        Plugin packages; their bin/ executables are found through
        LOOM_PLUGIN_PATH (set for login sessions and the user service).
      '';
    };

    userService = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Start the loom daemon as a systemd user service for every user.
        Disable it to only use the Steam wrapper (`loom run -- %command%`),
        or to manage the service with the Home Manager module instead.
      '';
    };

    can = {
      bitrate = lib.mkOption {
        type = lib.types.ints.positive;
        default = 500000;
        description = ''
          Bitrate for USB CAN adapters (can0, can1, ...), applied when they
          are plugged in. The Mazda RX8 runs at 500 kbit/s; the Audi A5 (B8)
          seat module is on 100 kbit/s fault-tolerant comfort CAN (see
          `can.adapters`).
        '';
      };
      restartMs = lib.mkOption {
        type = lib.types.ints.unsigned;
        default = 100;
        description = "Automatic bus-off recovery delay (0 disables).";
      };
      virtual = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Create the virtual CAN interface vcan0 for development without hardware.";
      };
      adapters = lib.mkOption {
        default = { };
        example = lib.literalExpression ''
          {
            # RX8 cluster and DIY controllers
            rig.serial = "0123456789ABCDEF0";
            # Audi seat: fault-tolerant comfort CAN
            seat = { serial = "FEDCBA987654321F0"; bitrate = 100000; };
          }
        '';
        description = ''
          Named USB CAN adapters, matched by USB serial number
          (`udevadm info -a /sys/class/net/can0 | grep serial`). Each one gets
          the attribute name as its interface name (use it as `interface` in
          loom's config) and its own bitrate, so several adapters on different
          buses come up the same way whichever is plugged in first. Adapters
          not listed here stay can0, can1, ... at `can.bitrate`.
        '';
        type = lib.types.attrsOf (lib.types.submodule {
          options = {
            serial = lib.mkOption {
              type = lib.types.str;
              description = "USB serial number of the adapter.";
            };
            bitrate = lib.mkOption {
              type = lib.types.ints.positive;
              default = cfg.can.bitrate;
              defaultText = lib.literalExpression "config.services.loom.can.bitrate";
              description = "Bitrate of the bus this adapter is on.";
            };
          };
        });
      };
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = lib.mapAttrsToList (name: _: {
      assertion = builtins.match "[a-zA-Z][a-zA-Z0-9_-]{0,14}" name != null
        && builtins.match "can[0-9]+" name == null;
      message = ''
        services.loom.can.adapters.${name}: the name becomes a network interface
        name: up to 15 letters, digits, _ or -, starting with a letter, and not
        canN (the kernel's own names).
      '';
    }) cfg.can.adapters ++ [{
      assertion = let serials = lib.mapAttrsToList (_: a: a.serial) cfg.can.adapters;
        in lib.length serials == lib.length (lib.unique serials);
      message = "services.loom.can.adapters: two adapters have the same serial.";
    }];

    environment.systemPackages = [ cfg.package pkgs.can-utils ];

    boot.kernelModules = [ "can" "can_raw" "gs_usb" ] ++ lib.optional cfg.can.virtual "vcan";

    # USB adapters (gs_usb / candleLight and other SocketCAN devices): set the
    # bitrate and bring the interface up as soon as it appears. Named adapters
    # are renamed first and marked, so the generic rule skips them. RUN runs
    # after the rename, so $name is the new name.
    services.udev.extraRules =
      let
        setup = bitrate: ''RUN+="${ip} link set $name type can bitrate ${toString bitrate}", RUN+="${pkgs.runtimeShell} -c '${ip} link set $name type can restart-ms ${toString cfg.can.restartMs} || true'", RUN+="${ip} link set $name up"'';
        named = lib.mapAttrsToList (name: a: ''
          ACTION=="add", SUBSYSTEM=="net", KERNEL=="can[0-9]*", ATTRS{serial}=="${a.serial}", ENV{LOOM_CAN}="1", NAME="${name}", ${setup a.bitrate}
        '') cfg.can.adapters;
      in
      lib.concatStrings named + ''
        ACTION=="add", SUBSYSTEM=="net", KERNEL=="can[0-9]*", ENV{LOOM_CAN}!="1", ${setup cfg.can.bitrate}
      '';

    systemd.services.vcan0 = lib.mkIf cfg.can.virtual {
      description = "Virtual CAN interface vcan0";
      wantedBy = [ "multi-user.target" ];
      after = [ "systemd-modules-load.service" ];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
      };
      script = ''
        ${ip} link show vcan0 >/dev/null 2>&1 || ${ip} link add dev vcan0 type vcan
        ${ip} link set vcan0 up
      '';
      preStop = "${ip} link delete vcan0 || true";
    };

    environment.sessionVariables = lib.mkIf (cfg.plugins != [ ]) {
      LOOM_PLUGIN_PATH = "${pluginPath}/bin";
    };

    hardware.uinput.enable = true;
    users.users = lib.genAttrs cfg.users (_: { extraGroups = [ "uinput" ]; });

    systemd.user.services.loom = lib.mkIf cfg.userService {
      description = "loom sim-rig hub";
      after = [ "graphical-session.target" ];
      wantedBy = [ "default.target" ];
      serviceConfig = {
        ExecStart = "${cfg.package}/bin/loom daemon";
        Restart = "on-failure";
        RestartSec = 2;
      };
      environment = lib.mkIf (cfg.plugins != [ ]) {
        LOOM_PLUGIN_PATH = "${pluginPath}/bin";
      };
    };
  };
}
