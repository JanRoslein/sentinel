#!/usr/bin/env python3
"""Generate web/logo.png — Sentinel mark: deep-green shield, white lens ring, action-blue iris."""
from PIL import Image, ImageDraw

S = 512
img = Image.new("RGBA", (S, S), (0, 0, 0, 0))
d = ImageDraw.Draw(img)
GREEN = (0, 60, 51, 255)    # deep-green #003c33
WHITE = (255, 255, 255, 255)
BLUE = (24, 99, 220, 255)   # action-blue #1863dc

pts = [(96, 72), (416, 72), (416, 264), (256, 456), (96, 264)]  # shield
d.polygon(pts, fill=GREEN)
cx, cy = 256, 208
d.ellipse((cx - 88, cy - 88, cx + 88, cy + 88), outline=WHITE, width=22)  # lens ring
d.ellipse((cx - 34, cy - 34, cx + 34, cy + 34), fill=BLUE)                # iris

img.save("web/logo.png")
print("wrote web/logo.png", img.size)
