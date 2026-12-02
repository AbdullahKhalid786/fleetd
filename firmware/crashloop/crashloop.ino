// Fleetd fault-injection firmware: crashes and restarts forever, never answers PING.
// Flashed by `fleet-inject esp-crashloop <id>`; only a reflash (golden image) fixes it.
// RGB LED flashes red briefly on each boot so the crash loop is visible.

#ifndef RGB_BUILTIN
#define RGB_BUILTIN 48
#endif

void setup() {
  Serial.begin(115200);
  rgbLedWrite(RGB_BUILTIN, 20, 0, 0);
  Serial.println("CRASHLOOP");     // deliberately not READY
  delay(300);
  // Null-pointer write -> LoadStoreError -> panic handler -> reboot, then again.
  volatile int *p = nullptr;
  *p = 42;
}

void loop() {}
