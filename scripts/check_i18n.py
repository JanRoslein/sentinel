#!/usr/bin/env python3
"""Validate web/i18n/*.json: valid JSON, non-empty string values, key set == en.json,
and the file set exactly matches the LANGS list in web/app.js."""
import json, sys, pathlib

HERE = pathlib.Path(__file__).resolve().parent.parent / "web" / "i18n"
# Keep in sync with LANGS in web/app.js (36 major European languages).
EXPECTED = {"en", "de", "fr", "es", "it", "pt", "nl", "pl", "cs", "sk", "sl", "hr",
            "bs", "sr", "mk", "bg", "el", "ro", "hu", "uk", "be", "ru", "tr", "sq",
            "lt", "lv", "et", "fi", "sv", "nb", "da", "is", "ga", "ca", "eu", "mt"}

en = json.loads((HERE / "en.json").read_text(encoding="utf-8"))
bad = []
files = sorted(HERE.glob("*.json"))
stems = {f.stem for f in files}
if stems != EXPECTED:
    bad.append(f"file set mismatch — missing {sorted(EXPECTED - stems)}, extra {sorted(stems - EXPECTED)}")

for f in files:
    try:
        data = json.loads(f.read_text(encoding="utf-8"))
    except Exception as e:
        bad.append(f"{f.name}: invalid JSON ({e})"); continue
    if not isinstance(data, dict) or any(not isinstance(v, str) or not v.strip() for v in data.values()):
        bad.append(f"{f.name}: all values must be non-empty strings"); continue
    missing = set(en) - set(data); extra = set(data) - set(en)
    if f.stem != "en":
        if missing: bad.append(f"{f.name}: missing {len(missing)} keys, e.g. {sorted(missing)[:4]}")
        if extra:   bad.append(f"{f.name}: unknown keys {sorted(extra)[:4]}")

if bad:
    print("I18N FAIL"); [print(" -", b) for b in bad]; sys.exit(1)
print(f"I18N OK ({len(files)} files, {len(en)} keys each)")
