# NixOS module: CAN interfaces and uinput access for loom.
#
# Import it from your system configuration:
#   imports = [ /path/to/loom/deploy/nixos/loom-can.nix ];
#
# Works with NetworkManager; doesn't need systemd-networkd.
{ pkgs, ... }:

let
  ip = "${pkgs.iproute2}/bin/ip";
  # Mazda RX8 (and most VAG comfort/drivetrain buses) run at 500 kbit/s.
  bitrate = "500000";
in
{
  boot.kernelModules = [ "can" "can_raw" "vcan" "gs_usb" ];

  # Virtual bus for development without hardware. Test with:
  #   candump vcan0   /   cansend vcan0 201#0FA0000000000000
  systemd.services.vcan0 = {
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

  # Real adapter (gs_usb / candleLight and other SocketCAN USB adapters):
  # set the bitrate and bring it up as soon as it is plugged in.
  # restart-ms recovers automatically from bus-off (e.g. while probing the seat).
  services.udev.extraRules = ''
    ACTION=="add", SUBSYSTEM=="net", KERNEL=="can[0-9]*", RUN+="${ip} link set $name type can bitrate ${bitrate} restart-ms 100", RUN+="${ip} link set $name up"
  '';

  # Lets loom create virtual joysticks (milestone 3). Adds a "uinput" group and
  # a udev rule for /dev/uinput. Add yourself to it:
  #   users.users.<you>.extraGroups = [ "uinput" ];
  hardware.uinput.enable = true;

  environment.systemPackages = [ pkgs.can-utils ];
}
