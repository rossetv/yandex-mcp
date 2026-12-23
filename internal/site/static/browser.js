// Only a script can read these; each form that asks for them posts them with what was typed.
for (const form of document.forms) {
  const fill = (name, value) => {
    const field = form.elements.namedItem(name);
    if (field) field.value = value;
  };
  fill("screen_width", screen.width);
  fill("screen_height", screen.height);
  fill("colour_depth", screen.colorDepth);
  fill("tz_offset", new Date().getTimezoneOffset());
  // A browser without Intl, or one that names no zone, sends an empty field.
  fill("tz_name", globalThis.Intl?.DateTimeFormat?.().resolvedOptions().timeZone ?? "");
}
