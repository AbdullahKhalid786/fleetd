// Fleetd golden firmware: answers health checks, can freeze on purpose.
// RGB LED: green = ready, blue blink = answered a PING, red = hung.
//
// Protocol is line-oriented: bytes are buffered and a command runs only when a
// complete line ending in '\n' arrives. Partial input, noise, or a line that is
// too long does nothing.

#ifndef RGB_BUILTIN
#define RGB_BUILTIN 48   // fallback pin; some boards use 38
#endif

const size_t LINE_CAP = 32;   // longest command is 4 chars; anything longer is noise
char line[LINE_CAP];
size_t lineLen = 0;
bool lineTooLong = false;     // discard the rest of an over-long line, up to its '\n'

void led(uint8_t r, uint8_t g, uint8_t b) {
  rgbLedWrite(RGB_BUILTIN, r, g, b);   // low values = dim, easier on the eyes
}

void handleLine(char *cmd) {
  // Trim trailing whitespace, so "PING\r\n" (CRLF terminals) also works.
  size_t n = strlen(cmd);
  while (n > 0 && isspace((unsigned char)cmd[n - 1])) {
    cmd[--n] = '\0';
  }

  if (strcmp(cmd, "PING") == 0) {
    led(0, 0, 30);                     // blue blink: probe answered
    Serial.println("PONG");
    delay(80);
    led(0, 20, 0);                     // back to green
  } else if (strcmp(cmd, "HANG") == 0) {
    led(20, 0, 0);                     // red: about to freeze
    Serial.println("HANGING");
    Serial.flush();                    // make sure HANGING leaves before we freeze
    while (true) { }
  }
  // Anything else (empty line, noise, unknown command) is ignored.
}

void setup() {
  Serial.begin(115200);
  led(0, 20, 0);                       // green: ready
  Serial.println("READY");
}

void loop() {
  while (Serial.available() > 0) {
    char c = (char)Serial.read();

    if (c == '\n') {
      if (!lineTooLong) {
        line[lineLen] = '\0';
        handleLine(line);
      }
      lineLen = 0;
      lineTooLong = false;
    } else if (lineTooLong) {
      // still inside an over-long line: drop bytes until '\n'
    } else if (lineLen < LINE_CAP - 1) {   // keep one byte for '\0'
      line[lineLen++] = c;
    } else {
      lineTooLong = true;
    }
  }
}
