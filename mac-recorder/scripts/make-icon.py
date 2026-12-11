#!/usr/bin/env python3
"""Рисует иконку «пИсалки» — ретро-микрофон (плоский вектор, Pillow).

Результат: Resources/AppIcon-1024.png (1024x1024). Сборка приложения
(build-app.sh) превращает его в AppIcon.icns через iconset/iconutil.
Рисуется в 4 раза больше и уменьшается — края гладкие без ручного сглаживания.
"""
import math
import os

from PIL import Image, ImageDraw, ImageFilter

S = 4  # суперсемплинг
W = 1024


def pt(x, y):
    return (x * S, y * S)


def box(x0, y0, x1, y1):
    return (x0 * S, y0 * S, x1 * S, y1 * S)


def lerp(a, b, t):
    return a + (b - a) * t


def lerp_color(c1, c2, t):
    return tuple(int(lerp(a, b, t)) for a, b in zip(c1, c2))


def vgradient(size, top, bottom):
    img = Image.new("RGB", (1, size), top)
    px = img.load()
    for y in range(size):
        px[0, y] = lerp_color(top, bottom, y / max(size - 1, 1))
    return img.resize((size, size))


def clipped(draw_fn, mask, base):
    """draw_fn(draw) рисует на чистом слое; слой режется маской и кладётся на base."""
    layer = Image.new("RGBA", base.size, (0, 0, 0, 0))
    draw_fn(ImageDraw.Draw(layer))
    base.alpha_composite(Image.composite(layer, Image.new("RGBA", base.size, (0, 0, 0, 0)), mask))


def main():
    out = os.path.join(os.path.dirname(__file__), "..", "Resources", "AppIcon-1024.png")
    big = W * S
    base = Image.new("RGBA", (big, big), (0, 0, 0, 0))
    d = ImageDraw.Draw(base)

    # Фон: скруглённый квадрат с вертикальным градиентом (жёлтый а-ля ретро-плакат).
    radius = 228 * S
    grad = vgradient(big, (255, 214, 64), (240, 172, 18)).convert("RGBA")
    mask = Image.new("L", (big, big), 0)
    ImageDraw.Draw(mask).rounded_rectangle([0, 0, big - 1, big - 1], radius, fill=255)
    base.alpha_composite(Image.composite(grad, Image.new("RGBA", (big, big), (0, 0, 0, 0)), mask))

    # Мягкое свечение за микрофоном.
    glow = Image.new("RGBA", (big, big), (0, 0, 0, 0))
    gd = ImageDraw.Draw(glow)
    gd.ellipse(box(512 - 330, 120, 512 + 330, 780), fill=(255, 255, 220, 72))
    glow = glow.filter(ImageFilter.GaussianBlur(90 * S))
    base.alpha_composite(glow)
    d = ImageDraw.Draw(base)

    cx = 512

    # --- стойка (вилка): плавная дуга от кольца микрофона к основанию ---
    def bezier(p0, p1, p2, steps=24):
        pts = []
        for i in range(steps + 1):
            u = i / steps
            x = (1 - u) ** 2 * p0[0] + 2 * (1 - u) * u * p1[0] + u * u * p2[0]
            y = (1 - u) ** 2 * p0[1] + 2 * (1 - u) * u * p1[1] + u * u * p2[1]
            pts.append((x, y))
        return pts

    yoke = bezier((cx - 148, 604), (cx - 268, 700), (cx - 196, 812)) + [(cx - 168, 856)]
    yoke_right = [(2 * cx - x, y) for x, y in reversed(yoke)]
    d.line([pt(x, y) for x, y in yoke], fill=(17, 77, 60, 255), width=30 * S, joint="curve")
    d.line([pt(x, y) for x, y in yoke_right], fill=(17, 77, 60, 255), width=30 * S, joint="curve")
    d.line([pt(x - 7, y) for x, y in yoke], fill=(126, 184, 164, 255), width=8 * S, joint="curve")
    d.line([pt(x - 7, y) for x, y in yoke_right], fill=(126, 184, 164, 255), width=8 * S, joint="curve")

    # --- головка микрофона: контур (купол + сужение к горловине) ---
    control = [(118, 24), (150, 118), (200, 190), (260, 226), (330, 240), (420, 232), (480, 198), (530, 158), (580, 130)]

    def half_width(y):
        if y <= control[0][0]:
            return control[0][1]
        if y >= control[-1][0]:
            return control[-1][1]
        for i in range(len(control) - 1):
            y0, w0 = control[i]
            y1, w1 = control[i + 1]
            if y <= y1:
                ym = control[i - 1][1] if i > 0 else w0
                yp = control[i + 2][1] if i + 2 < len(control) else w1
                u = (y - y0) / (y1 - y0)
                # Catmull-Rom по ширине между соседними точками.
                return 0.5 * ((2 * w0) + (-ym + w1) * u + (2 * ym - 5 * w0 + 4 * w1 - yp) * u * u
                              + (-ym + 3 * w0 - 3 * w1 + yp) * u * u * u)
        return control[-1][1]

    outline = []
    y = 118
    while y <= 580:
        outline.append((cx - half_width(y), y))
        y += 6
    y = 580
    while y >= 118:
        outline.append((cx + half_width(y), y))
        y -= 6
    head_mask = Image.new("L", (big, big), 0)
    ImageDraw.Draw(head_mask).polygon([pt(x, yy) for x, yy in outline], fill=255)

    # Заливка головки вертикальным металлическим градиентом.
    head_grad = vgradient(big, (243, 246, 244), (150, 168, 164)).convert("RGBA")
    base.alpha_composite(Image.composite(head_grad, Image.new("RGBA", (big, big), (0, 0, 0, 0)), head_mask))
    d = ImageDraw.Draw(base)

    def grille(draw):
        # Горизонтальные рёбра решётки.
        yy = 214
        while yy <= 548:
            draw.line([pt(cx - 260, yy), pt(cx + 260, yy)], fill=(18, 84, 66, 235), width=11 * S)
            yy += 38
        # Центральные вертикальные рёбра: крайние короче (головка сужается книзу).
        for dx in (-120, -40, 40, 120):
            start_y = 330 - 200 * math.sqrt(max(0.0, 1 - (dx / 240) ** 2)) + 26
            end_y = 556 - abs(dx) * 0.62
            draw.line([pt(cx + dx, start_y), pt(cx + dx, end_y)], fill=(46, 122, 102, 175), width=13 * S)

    clipped(grille, head_mask, base)

    # Объём головки: размытые тень справа и блик слева, обрезанные контуром.
    shade = Image.new("RGBA", (big, big), (0, 0, 0, 0))
    sd = ImageDraw.Draw(shade)
    sd.ellipse(box(cx + 96, 140, cx + 258, 575), fill=(40, 110, 92, 110))
    sd.ellipse(box(cx - 216, 170, cx - 104, 420), fill=(255, 255, 255, 105))
    shade = shade.filter(ImageFilter.GaussianBlur(16 * S))
    base.alpha_composite(Image.composite(shade, Image.new("RGBA", (big, big), (0, 0, 0, 0)), head_mask))
    d = ImageDraw.Draw(base)
    base = base.filter(ImageFilter.GaussianBlur(0))  # проявить изменения
    d = ImageDraw.Draw(base)
    # Контур головки поверх рёбер.
    d.line([pt(x, yy) for x, yy in outline] + [pt(*outline[0])], fill=(14, 54, 42, 255), width=9 * S, joint="curve")

    # --- зелёное эмалированное кольцо под головкой ---
    d.rounded_rectangle(box(cx - 152, 566, cx + 152, 622), 20 * S, fill=(24, 122, 92, 255), outline=(10, 54, 40, 255), width=6 * S)
    d.line([pt(cx - 140, 584), pt(cx + 140, 584)], fill=(170, 230, 205, 255), width=9 * S)
    d.line([pt(cx - 140, 606), pt(cx + 140, 606)], fill=(10, 74, 56, 255), width=7 * S)

    # --- горловина и корпус ---
    d.polygon([pt(cx - 104, 622), pt(cx + 104, 622), pt(cx + 86, 690), pt(cx - 86, 690)], fill=(20, 92, 72, 255))
    body_mask = Image.new("L", (big, big), 0)
    ImageDraw.Draw(body_mask).rounded_rectangle(box(cx - 98, 676, cx + 98, 852), 42 * S, fill=255)
    body_grad = vgradient(big, (36, 138, 110), (14, 66, 52)).convert("RGBA")
    base.alpha_composite(Image.composite(body_grad, Image.new("RGBA", (big, big), (0, 0, 0, 0)), body_mask))
    d = ImageDraw.Draw(base)

    def body_detail(draw):
        draw.rounded_rectangle(box(cx - 72, 692, cx - 30, 838), 20 * S, fill=(255, 255, 255, 56))
        draw.rounded_rectangle(box(cx + 44, 720, cx + 74, 790), 12 * S, fill=(222, 230, 226, 255))

    clipped(body_detail, body_mask, base)
    d = ImageDraw.Draw(base)
    d.rounded_rectangle(box(cx - 98, 676, cx + 98, 852), 42 * S, outline=(16, 26, 33, 255), width=7 * S)

    # --- основание ---
    base_mask = Image.new("L", (big, big), 0)
    ImageDraw.Draw(base_mask).pieslice(box(cx - 236, 792, cx + 236, 942), start=180, end=360, fill=255)
    base_grad = vgradient(big, (34, 120, 98), (12, 58, 46)).convert("RGBA")
    base.alpha_composite(Image.composite(base_grad, Image.new("RGBA", (big, big), (0, 0, 0, 0)), base_mask))
    d = ImageDraw.Draw(base)
    d.arc(box(cx - 236, 792, cx + 236, 942), start=180, end=360, fill=(230, 236, 232, 255), width=10 * S)
    d.rectangle(box(cx - 236, 864, cx + 236, 878), fill=(8, 46, 36, 255))

    # --- звуковые дуги по бокам головки ---
    for inset, alpha in ((0, 255), (44, 150)):
        d.arc(box(cx - 330 - inset, 180 - inset, cx - 205 + inset, 470 + inset),
              start=120, end=240, fill=(16, 96, 72, alpha), width=20 * S)
        d.arc(box(cx + 205 - inset, 180 - inset, cx + 330 + inset, 470 + inset),
              start=300, end=60, fill=(16, 96, 72, alpha), width=20 * S)

    # --- маленькая звезда-блик ---
    sx, sy, r = 770, 205, 34
    d.polygon([pt(sx, sy - r), pt(sx + r // 3, sy - r // 3), pt(sx + r, sy), pt(sx + r // 3, sy + r // 3),
               pt(sx, sy + r), pt(sx - r // 3, sy + r // 3), pt(sx - r, sy), pt(sx - r // 3, sy - r // 3)],
              fill=(14, 84, 64, 255))

    result = base.resize((W, W), Image.LANCZOS)
    result.save(out)
    print("Готово:", os.path.normpath(out), result.size)


if __name__ == "__main__":
    main()
