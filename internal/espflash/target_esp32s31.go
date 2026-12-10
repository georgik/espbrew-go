package espflash

// ESP32-S31 target definition.
//
// The ESP32-S31 is a RISC-V (riscv32imafc) dual-core Wi-Fi 6 / BT 5.4 chip.
// Its ROM bootloader speaks the same SLIP protocol as the other RISC-V
// families (C3/C5/C6/H2): chip identification via GET_SECURITY_INFO (chip ID
// 32), no magic-value register, compressed flash commands, change-baud.
//
// Reference values are taken from:
//   - esptool/targets/esp32s31.py (ESP32S31ROM, inherits ESP32C5ROM)
//   - espflash (Rust) espflash/src/target/mod.rs (Chip::Esp32s31)
//
// Notable S31-specific values:
//   - SPI register base is 0x20501000 (the C3/C5/C6 0x6000xxxx base does not
//     exist on this chip).
//   - SPI_ADDR_REG_MSB is explicitly False in esptool (the base ESPLoader
//     default is True).
//   - The bootloader lives at flash offset 0x2000 (the first two sectors are
//     reserved for factory/FE purposes), like the C5.
//   - The LP/RTC watchdog block sits at 0x20801000.
//
// PostConnect is intentionally nil: esptool's S31 inherits the C5
// _post_connect, which detects the USB-Serial-JTAG interface through a ROM
// .bss register (UART_DEV_BUF_NO) whose S31 address is not documented in
// esptool/espflash. Boards reached through a USB-UART bridge (the cluster
// setup) do not need that detection; the watchdog-disable path is only
// required for native USB-JTAG connections. If a native-USB S31 shows a
// mid-flash reset, add the S31 UART_DEV_BUF_NO address and a post-connect
// here (see target_esp32c5.go for the pattern).

var defESP32S31 = &chipDef{
	ChipType:       ChipESP32S31,
	Name:           "ESP32-S31",
	ImageChipID:    32,
	UsesMagicValue: false, // Uses chip ID via GET_SECURITY_INFO

	SPIRegBase:  0x20501000,
	SPIUSROffs:  0x18,
	SPIUSR1Offs: 0x1C,
	SPIUSR2Offs: 0x20,
	SPIMOSIOffs: 0x24,
	SPIMISOOffs: 0x98,
	SPIW0Offs:   0x58,

	SPIMISODLenOffs: 0x28,
	SPIMOSIDLenOffs: 0x24,

	SPIAddrRegMSB: false,

	// UART block base 0x2038A000 (esptool: UART_DATE_REG_ADDR = base + 0x8C).
	// The clock-divider register follows the standard UART +0x14 offset.
	UARTDateReg: 0x2038A08C,
	UARTClkDiv:  0x2038A014,
	XTALClkDiv:  1, // XTAL is fixed 40 MHz on the S31

	BootloaderFlashOffset: 0x2000,

	SupportsEncryptedFlash: true,
	ROMHasCompressedFlash:  true,
	ROMHasChangeBaud:       true,

	// esptool ESP32S31ROM inherits FLASH_FREQUENCY from ESP32C5ROM.
	FlashFrequency: map[string]byte{
		"80m": 0xF,
		"40m": 0x0,
		"20m": 0x2,
	},

	FlashSizes: defaultFlashSizes(),
}

// esp32s31LPWDT register block (esptool ESP32S31ROM: DR_REG_LP_WDT_BASE).
// Kept here for a future post-connect watchdog-disable path; unused while
// PostConnect is nil.
const (
	esp32s31LPWDTBase     uint32 = 0x20801000
	esp32s31LPWDTConfig0  uint32 = esp32s31LPWDTBase + 0x00
	esp32s31LPWDTConfig1  uint32 = esp32s31LPWDTBase + 0x04
	esp32s31LPWDTWProtect uint32 = esp32s31LPWDTBase + 0x18
	esp32s31LPWDTSWDConf  uint32 = esp32s31LPWDTBase + 0x1C
	esp32s31LPWDTSWDWProt uint32 = esp32s31LPWDTBase + 0x20
)
