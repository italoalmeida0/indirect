package migrations

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"indirect/indirect-code-daemon/internal/durable"
)

// v7 migrates user skill icon identifiers in <slot>/skills/*.js from the
// retired "lucide:<name>" prefix to canonical "iconoven:<name>" names so
// existing user skills continue to load after packages/skills drops the legacy
// "lucide:" prefix.
//
// Rules:
//   - Quoted "lucide:<name>" (double, single, or backtick, case-insensitive
//     prefix) is mapped through v7LucideRenameMap (semantic equivalents) or
//     v7LucideVerbatimSet (exact IconOven names), falling back to
//     v7DefaultIconOvenIcon ("iconoven:sparkles") for any unmapped name.
//   - Bare renamed icon properties (e.g. icon: "blocks") are upgraded to their
//     mapped "iconoven:<name>" equivalent; bare icons that already exist
//     verbatim in IconOven are untouched because skills.go normalizes bare
//     names to "iconoven:<name>".
//   - "mdi:*" icons and non-.js files are untouched.
//   - Rewrites are atomic via durable.Write (safe with hardlinked slot files)
//     and strictly idempotent.

const v7DefaultIconOvenIcon = "iconoven:sparkles"

func init() {
	register(Migration{
		Version: 7,
		Name:    "migrate user skill icons from lucide to iconoven",
		Apply:   applyV7,
		Verify:  verifyV7,
	})
}

var (
	v7LucideValueRe = regexp.MustCompile(`^\s*(?i:lucide):([a-zA-Z0-9-]+)\s*$`)
	v7BareValueRe   = regexp.MustCompile(`^\s*([a-zA-Z0-9-]+)\s*$`)
)

// v7LucideRenameMap maps Lucide icon names that do not exist verbatim in
// IconOven (or had degenerate IconOven aliases) to their canonical IconOven
// rounded stroke equivalents.
var v7LucideRenameMap = map[string]string{
	"arrow-down-wide-narrow":  "sort-descending",
	"arrow-left-right":        "swap-horizontal",
	"arrow-up-narrow-wide":    "sort-ascending",
	"audio-lines":             "audio-wave",
	"ban":                     "no-entry",
	"bar-chart-2":             "chart-combo",
	"blocks":                  "building-blocks",
	"box":                     "cube",
	"building-2":              "buildings",
	"chart-column":            "chart-bar",
	"chart-no-axes-combined":  "chart-grow",
	"chart-pie":               "pie-chart",
	"check-circle-2":          "check-circle",
	"check-square":            "checkbox",
	"chevrons-down-up":        "shrink",
	"chevrons-up-down":        "chevron-up-down",
	"circle":                  "bullet-sign",
	"circle-alert":            "alert-circle",
	"circle-check":            "check-circle",
	"circle-dot":              "record",
	"circle-off":              "empty-set",
	"circle-pause":            "pause-circle",
	"circle-slash":            "empty-set",
	"circle-stop":             "stop-circle",
	"circle-x":                "x-circle",
	"clock-3":                 "clock",
	"code-2":                  "braces",
	"cog":                     "settings",
	"columns-2":               "layout-split",
	"database-backup":         "backup-shield",
	"dices":                   "dice-pair",
	"dollar-sign":             "dollar",
	"edit-3":                  "edit",
	"ellipsis":                "more-horizontal",
	"file-archive":            "file-zip",
	"file-pen-line":           "file-edit",
	"file-warning":            "file-broken",
	"flame":                   "fire",
	"flask-conical":           "flask",
	"fold-vertical":           "shrink",
	"folder-git-2":            "folder-stack",
	"folder-root":             "folder-tree",
	"funnel":                  "filter",
	"gamepad-2":               "gamepad",
	"grip-vertical":           "drag-handle",
	"hand":                    "hand-stop",
	"hard-drive-download":     "hard-drive",
	"hash":                    "hashtag",
	"image-off":               "image-x",
	"key-round":               "key",
	"languages":               "translate",
	"layers-2":                "layers",
	"layout-grid":             "grid",
	"layout-template":         "layout-cards",
	"link-2":                  "link",
	"list-filter":             "filter",
	"list-plus":               "list-ordered",
	"list-todo":               "list-checks",
	"loader":                  "progress-ring",
	"loader-circle":           "progress-ring",
	"lock-keyhole":            "lock",
	"maximize-2":              "maximize",
	"message-circle":          "message",
	"message-circle-question": "message-question",
	"message-square":          "message-text",
	"message-square-text":     "message-text",
	"messages-square":         "messages",
	"minimize-2":              "minimize",
	"notebook-pen":            "notebook-edit",
	"octagon-x":               "stop-sign",
	"panel-left-close":        "sidebar-left",
	"panel-left-open":         "drawer-side",
	"panel-right-close":       "arrow-right-to-line",
	"panel-right-open":        "sidebar-right",
	"refresh-cw":              "refresh",
	"scale":                   "balance-scale",
	"scan-search":             "eye-scan",
	"scroll-text":             "scroll",
	"search-x":                "empty-state",
	"share-2":                 "share-nodes",
	"shield-ban":              "shield-x",
	"shield-off":              "shield-x",
	"slash":                   "command-palette",
	"sliders-horizontal":      "sliders",
	"square":                  "stop",
	"square-pen":              "pen-paper",
	"terminal-square":         "terminal",
	"test-tube-2":             "test-tube",
	"timer-off":               "alarm-off",
	"trash-2":                 "trash",
	"triangle-alert":          "alert-triangle",
	"type":                    "file-font",
	"undo-2":                  "undo",
	"unplug":                  "unlink",
	"upload-cloud":            "cloud-upload",
	"user-round":              "user",
	"wand-sparkles":           "magic-wand",
	"waypoints":               "graph-nodes",
	"x":                       "close",
	"zap":                     "inference-bolt",
}

// v7LucideVerbatimSet lists Lucide icon names that exist verbatim as rounded
// stroke icons in @iconify-json/iconoven.
var v7LucideVerbatimSet = map[string]bool{
	"accessibility": true, "activity": true, "air-vent": true, "alarm-check": true,
	"alarm-minus": true, "alarm-plus": true, "album": true, "alert-circle": true,
	"alert-triangle": true, "align-center": true, "align-justify": true, "align-left": true,
	"align-right": true, "ambulance": true, "ampersand": true, "anchor": true, "angle": true,
	"angry": true, "antenna": true, "aperture": true, "app-window": true, "apple": true,
	"archive": true, "archive-restore": true, "archive-x": true, "area-chart": true, "armchair": true,
	"arrow-big-down": true, "arrow-big-left": true, "arrow-big-right": true, "arrow-big-up": true,
	"arrow-down": true, "arrow-down-circle": true, "arrow-down-from-line": true,
	"arrow-down-left": true, "arrow-down-left-square": true, "arrow-down-right": true,
	"arrow-down-right-square": true, "arrow-down-square": true, "arrow-down-to-dot": true,
	"arrow-down-to-line": true, "arrow-left": true, "arrow-left-circle": true,
	"arrow-left-from-line": true, "arrow-left-square": true, "arrow-left-to-line": true,
	"arrow-right": true, "arrow-right-circle": true, "arrow-right-from-line": true,
	"arrow-right-square": true, "arrow-right-to-line": true, "arrow-up": true,
	"arrow-up-circle": true, "arrow-up-down": true, "arrow-up-from-dot": true,
	"arrow-up-from-line": true, "arrow-up-left": true, "arrow-up-left-square": true,
	"arrow-up-right": true, "arrow-up-right-from-circle": true, "arrow-up-right-square": true,
	"arrow-up-square": true, "arrow-up-to-line": true, "asterisk": true, "at-sign": true,
	"atom": true, "avocado": true, "award": true, "axe": true, "baby": true, "backpack": true,
	"bacon": true, "badge-check": true, "baggage-claim": true, "balloon": true, "banana": true,
	"bandage": true, "bar-chart-horizontal": true, "barcode": true, "battery": true,
	"battery-charging": true, "battery-full": true, "battery-low": true, "battery-medium": true,
	"battery-warning": true, "beaker": true, "bed": true, "beer": true, "bell": true,
	"bell-check": true, "bell-dot": true, "bell-minus": true, "bell-off": true, "bell-plus": true,
	"bell-ring": true, "bike": true, "binary": true, "binoculars": true, "biohazard": true,
	"bird": true, "birdhouse": true, "bitcoin": true, "blender": true, "bluetooth": true,
	"bold": true, "bolt": true, "bomb": true, "bone": true, "bone-fracture": true, "book": true,
	"book-alert": true, "book-audio": true, "book-bookmark": true, "book-check": true,
	"book-heart": true, "book-lock": true, "book-minus": true, "book-open": true,
	"book-open-text": true, "book-plus": true, "book-search": true, "book-x": true, "bookmark": true,
	"bookmark-check": true, "bookmark-minus": true, "bookmark-off": true, "bookmark-plus": true,
	"bookmark-x": true, "bot": true, "bot-off": true, "bot-plus": true, "bow-arrow": true,
	"braces": true, "brackets": true, "brain": true, "brain-circuit": true, "brick-wall": true,
	"bridge": true, "briefcase": true, "briefcase-plus": true, "broccoli": true, "broom": true,
	"brush": true, "bug": true, "bug-off": true, "building": true, "bus": true, "cable-car": true,
	"cake": true, "cake-slice": true, "calculator": true, "calendar": true, "calendar-check": true,
	"calendar-clock": true, "calendar-days": true, "calendar-heart": true, "calendar-minus": true,
	"calendar-off": true, "calendar-plus": true, "calendar-range": true, "calendar-search": true,
	"calendar-x": true, "calendars": true, "camera": true, "camera-off": true, "candy": true,
	"candy-cane": true, "cap": true, "captions-off": true, "car": true, "car-battery": true,
	"car-front": true, "caravan": true, "carrot": true, "case-lower": true, "case-upper": true,
	"cast": true, "castle": true, "cat": true, "cctv": true, "certificate": true, "chart-area": true,
	"chart-bar": true, "chart-bar-stacked": true, "chart-line": true, "chart-quadrant": true,
	"chart-radar": true, "chart-scatter": true, "check": true, "check-circle": true, "cheese": true,
	"chef-hat": true, "cherry": true, "chess-bishop": true, "chess-king": true, "chess-knight": true,
	"chess-pawn": true, "chess-queen": true, "chess-rook": true, "chevron-down": true,
	"chevron-down-circle": true, "chevron-down-square": true, "chevron-first": true,
	"chevron-last": true, "chevron-left": true, "chevron-left-circle": true,
	"chevron-left-square": true, "chevron-right": true, "chevron-right-circle": true,
	"chevron-right-square": true, "chevron-up": true, "chevron-up-circle": true,
	"chevron-up-square": true, "chevrons-down": true, "chevrons-left": true,
	"chevrons-left-right": true, "chevrons-right": true, "chevrons-right-left": true,
	"chevrons-up": true, "church": true, "cinema": true, "clapperboard": true,
	"clipboard": true, "clipboard-check": true, "clipboard-clock": true, "clipboard-copy": true,
	"clipboard-edit": true, "clipboard-list": true, "clipboard-minus": true, "clipboard-plus": true,
	"clipboard-signature": true, "clipboard-x": true, "clock": true, "clock-alert": true,
	"clock-check": true, "clock-plus": true, "cloud": true, "cloud-alert": true, "cloud-check": true,
	"cloud-download": true, "cloud-drizzle": true, "cloud-fog": true, "cloud-lightning": true,
	"cloud-moon": true, "cloud-moon-rain": true, "cloud-off": true, "cloud-rain": true,
	"cloud-snow": true, "cloud-sun": true, "cloud-sun-rain": true, "cloud-sync": true,
	"cloud-upload": true, "cloudy": true, "clover": true, "code": true, "code-xml": true,
	"coffee": true, "coins": true, "command": true, "compass": true, "component": true,
	"concierge-bell": true, "cone": true, "container": true, "contrast": true, "cookie": true,
	"cooking-pot": true, "copy": true, "copy-check": true, "copy-plus": true, "copy-x": true,
	"copyright": true, "corner-down-left": true, "corner-down-right": true, "corner-left-down": true,
	"corner-left-up": true, "corner-right-down": true, "corner-right-up": true,
	"corner-up-left": true, "corner-up-right": true, "cpu": true, "credit-card": true,
	"credit-card-check": true, "credit-card-minus": true, "credit-card-plus": true,
	"credit-card-x": true, "croissant": true, "crop": true, "crosshair": true, "crown": true,
	"cuboid": true, "cupcake": true, "cylinder": true, "dam": true, "database": true,
	"database-check": true, "database-minus": true, "database-plus": true, "database-search": true,
	"database-x": true, "diameter": true, "diamond": true, "diff": true, "disc": true, "divide": true,
	"dna": true, "dog": true, "doghouse": true, "dome": true, "donut": true, "door-open": true,
	"download": true, "drill": true, "drone": true, "droplet": true, "drum": true, "drumstick": true,
	"dumbbell": true, "ear": true, "earbuds": true, "earth": true, "eclipse": true, "edit": true,
	"egg": true, "egg-off": true, "eject": true, "ellipse": true, "engine": true, "eraser": true,
	"ethernet-port": true, "euro": true, "ev-charger": true, "expand": true, "external-link": true,
	"eye": true, "eye-off": true, "face-angry": true, "face-expressionless": true, "factory": true,
	"fan": true, "fast-forward": true, "faucet": true, "feather": true, "fence": true,
	"ferris-wheel": true, "file": true, "file-audio": true, "file-braces": true, "file-check": true,
	"file-clock": true, "file-code": true, "file-database": true, "file-diff": true,
	"file-edit": true, "file-heart": true, "file-image": true, "file-key": true, "file-lock": true,
	"file-minus": true, "file-music": true, "file-plus": true, "file-question": true,
	"file-scan": true, "file-search": true, "file-signature": true, "file-spreadsheet": true,
	"file-stack": true, "file-terminal": true, "file-text": true, "file-video": true,
	"file-x": true, "files": true, "film": true, "filter": true,
	"filter-x": true, "fingerprint": true, "fire-extinguisher": true, "fish": true,
	"fishing-rod": true, "flag": true, "flag-off": true, "flashlight": true, "flask-round": true,
	"flip-horizontal": true, "flip-vertical": true, "flower": true, "focus": true, "folder": true,
	"folder-archive": true, "folder-bookmark": true, "folder-check": true, "folder-clock": true,
	"folder-code": true, "folder-edit": true, "folder-heart": true, "folder-key": true,
	"folder-lock": true, "folder-minus": true, "folder-open": true, "folder-plus": true,
	"folder-search": true, "folder-sync": true, "folder-tree": true, "folder-user": true,
	"folder-users": true, "folder-x": true, "folders": true, "fork-knife": true, "forklift": true,
	"forward": true, "frame": true, "frown": true, "fuel": true, "fullscreen": true,
	"galaxy": true, "gamepad": true, "gauge": true, "gavel": true, "gem": true, "ghost": true,
	"gift": true, "git-branch": true, "git-branch-plus": true, "git-commit": true,
	"git-compare": true, "git-fork": true, "git-graph": true, "git-merge": true,
	"git-pull-request": true, "git-pull-request-draft": true, "glasses": true, "globe": true,
	"globe-check": true, "globe-lock": true, "globe-off": true, "globe-plus": true, "globe-x": true,
	"goal": true, "gpu": true, "graduation-cap": true, "grid": true, "guitar": true,
	"half-note": true, "ham": true, "hammer": true, "hand-fist": true, "hand-truck": true,
	"handbag": true, "handshake": true, "hard-drive": true, "hard-drive-upload": true,
	"hard-hat": true, "haze": true, "heading": true, "heading-1": true, "heading-2": true,
	"heading-3": true, "heading-4": true, "heading-5": true, "heading-6": true, "headphones": true,
	"headset": true, "heart": true, "heart-crack": true, "heart-minus": true, "heart-off": true,
	"heart-plus": true, "heart-pulse": true, "heart-x": true, "heater": true, "helicopter": true,
	"help-circle": true, "hexagon": true, "highlighter": true, "history": true, "hockey-stick": true,
	"home": true, "hospital": true, "hot-air-balloon": true, "hotel": true, "hourglass": true,
	"ice-cream": true, "ice-cream-cone": true, "id-card": true, "image": true, "image-minus": true,
	"image-plus": true, "images": true, "inbox": true, "indent": true, "infinity": true, "info": true,
	"italic": true, "iv-bag": true, "jacket": true, "joystick": true, "kanban": true, "kayak": true,
	"key": true, "keyboard": true, "keyboard-off": true, "lambda": true, "lamp": true,
	"land-plot": true, "landmark": true, "laptop": true, "laser": true, "lasso": true, "laugh": true,
	"layers": true, "layers-minus": true, "layers-plus": true, "layout-dashboard": true,
	"layout-list": true, "leaf": true, "lens": true, "lens-convex": true, "letter-spacing": true,
	"library": true, "life-buoy": true, "lightbulb": true, "lightbulb-off": true, "lighthouse": true,
	"line-chart": true, "line-height": true, "link": true, "list": true, "list-check": true,
	"list-checks": true, "list-collapse": true, "list-minus": true, "list-ordered": true,
	"list-tree": true, "list-x": true, "locate": true, "locate-off": true,
	"lock": true, "log-in": true, "log-out": true, "lollipop": true,
	"luggage": true, "magnet": true, "mail": true, "mail-check": true, "mail-clock": true,
	"mail-minus": true, "mail-open": true, "mail-plus": true, "mail-question": true,
	"mail-search": true, "mail-x": true, "mailbox": true, "mails": true, "map": true,
	"map-minus": true, "map-pin": true, "map-pin-check": true, "map-pin-minus": true,
	"map-pin-off": true, "map-pin-plus": true, "map-pin-x": true, "map-plus": true, "maximize": true,
	"medal": true, "megaphone": true, "megaphone-off": true, "menu": true, "menu-square": true,
	"metronome": true, "mic": true, "mic-off": true, "microscope": true, "microwave": true,
	"milestone": true, "milk": true, "minimize": true, "minus": true, "minus-circle": true,
	"minus-square": true, "monitor": true, "monitor-check": true, "monitor-off": true,
	"monitor-x": true, "moon": true, "mop": true, "moped": true, "more-horizontal": true,
	"more-vertical": true, "mosque": true, "motorbike": true, "mountain": true, "mouse": true,
	"mouse-off": true, "move": true, "move-diagonal": true, "move-diagonal-2": true,
	"move-horizontal": true, "move-vertical": true, "music": true, "navigation": true,
	"navigation-off": true, "network": true, "newspaper": true, "notebook": true, "nut": true,
	"octagon": true, "omega": true, "orbit": true, "outdent": true, "package": true,
	"package-check": true, "package-minus": true, "package-open": true, "package-plus": true,
	"package-search": true, "package-x": true, "paint-bucket": true, "paint-roller": true,
	"palette": true, "panda": true, "paperclip": true, "park": true, "parking-meter": true,
	"party-popper": true, "pause": true, "pause-circle": true, "paw-print": true, "pen": true,
	"pen-off": true, "pen-tool": true, "pencil": true, "pencil-ruler": true, "pentagon": true,
	"percent": true, "perfume-bottle": true, "person-standing": true, "phi": true, "phone": true,
	"phone-call": true, "phone-incoming": true, "phone-missed": true, "phone-off": true,
	"phone-outgoing": true, "pi": true, "piano": true, "pickaxe": true, "picture-in-picture": true,
	"pie-chart": true, "piggy-bank": true, "pilcrow": true, "pill": true, "pill-bottle": true,
	"pin": true, "pin-off": true, "pipette": true, "pizza": true, "plane": true,
	"plane-landing": true, "plane-takeoff": true, "plant-pot": true, "play": true,
	"play-circle": true, "play-square": true, "playing-card": true, "playing-cards": true,
	"plug": true, "plus": true, "plus-circle": true, "plus-square": true, "podcast": true,
	"podium": true, "popcorn": true, "popsicle": true, "power": true, "presentation": true,
	"printer": true, "printer-3d": true, "printer-check": true, "printer-x": true, "projector": true,
	"puzzle": true, "pyramid": true, "qr-code": true, "quote": true, "rabbit": true, "radar": true,
	"radiation": true, "radio": true, "radio-off": true, "rainbow": true, "rat": true, "ratio": true,
	"receipt": true, "redo": true, "refresh-ccw": true, "regex": true, "repeat": true,
	"repeat-off": true, "replace-all": true, "reply": true, "reply-all": true, "rewind": true,
	"road": true, "robot-arm": true, "robot-vacuum": true, "rocket": true, "rocking-chair": true,
	"rose": true, "rotate-ccw": true, "rotate-cw": true, "route": true, "route-off": true,
	"router": true, "rss": true, "rugby-ball": true, "ruler": true, "sailboat": true, "salad": true,
	"sandwich": true, "satellite": true, "satellite-dish": true, "save": true, "scan": true,
	"scan-barcode": true, "scatter-chart": true, "school": true, "scissors": true, "scooter": true,
	"screw": true, "scroll": true, "search": true, "search-check": true,
	"send": true, "server": true, "server-plus": true, "settings": true, "shapes": true,
	"share": true, "shell": true, "shield": true, "shield-alert": true, "shield-check": true,
	"shield-half": true, "shield-keyhole": true, "shield-lock": true, "shield-minus": true,
	"shield-plus": true, "shield-question": true, "shield-user": true, "shield-x": true, "ship": true,
	"ship-wheel": true, "shirt": true, "shopping-bag": true, "shovel": true, "shower-head": true,
	"shredder": true, "shrimp": true, "shrimp-off": true, "shrink": true, "shuffle": true,
	"sigma": true, "signal": true, "signature": true, "signpost": true, "siren": true,
	"siren-off": true, "skip-back": true, "skip-forward": true, "skull": true, "sliders": true,
	"sliders-vertical": true, "smartphone": true, "smile": true, "snail": true, "snowflake": true,
	"sofa": true, "solar-panel": true, "soup": true, "sparkle": true, "sparkles": true,
	"speaker": true, "spell-check": true, "spotlight": true, "sprout": true,
	"squircle": true, "squirrel": true, "stamp": true, "star": true, "star-check": true,
	"star-half": true, "star-off": true, "step-back": true, "stethoscope": true, "sticker": true,
	"sticky-note": true, "sticky-note-plus": true, "sticky-note-x": true, "sticky-notes": true,
	"stop-circle": true, "store": true, "strikethrough": true, "subscript": true, "subtitles": true,
	"sun": true, "sun-snow": true, "sunrise": true, "sunset": true, "superscript": true,
	"sword": true, "syringe": true, "table": true, "tablet": true, "tag": true, "tag-plus": true,
	"tag-x": true, "tags": true, "target": true, "telescope": true, "tent": true, "terminal": true,
	"test-tube": true, "test-tubes": true, "text-cursor": true, "text-select": true,
	"text-selection": true, "text-wrap": true, "thermometer": true, "thermometer-sun": true,
	"thumbs-down": true, "thumbs-up": true, "tic-tac-toe": true, "ticket": true, "ticket-check": true,
	"ticket-minus": true, "ticket-plus": true, "ticket-x": true, "timeline": true, "timer": true,
	"timer-reset": true, "toilet": true, "toolbox": true, "toothbrush": true, "tornado": true,
	"torus": true, "tractor": true, "traffic-cone": true, "train": true, "trash": true,
	"trending-down": true, "trending-up": true, "triangle": true, "trophy": true, "truck": true,
	"turntable": true, "turtle": true, "tv": true, "umbrella": true, "underline": true, "undo": true,
	"ungroup": true, "university": true, "unlink": true, "unlock": true, "unlock-keyhole": true,
	"upload": true, "usb": true, "user": true, "user-check": true, "user-circle": true,
	"user-group": true, "user-key": true, "user-lock": true, "user-minus": true, "user-pen": true,
	"user-plus": true, "user-search": true, "user-shield": true, "user-square": true,
	"user-star": true, "user-x": true, "users": true, "variable": true, "vault": true,
	"verified": true, "video": true, "video-off": true, "virus": true, "voicemail": true,
	"volleyball": true, "volume": true, "volume-off": true, "vote": true, "wallet": true,
	"wallet-cards": true, "warehouse": true, "washing-machine": true, "watch": true, "webcam": true,
	"webcam-off": true, "webhook": true, "webhook-off": true, "wheat": true, "whistle": true,
	"wifi": true, "wifi-lock": true, "wifi-low": true, "wifi-off": true, "wind": true, "wine": true,
	"workflow": true, "wrench": true, "x-circle": true, "x-square": true, "zodiac-aquarius": true,
	"zodiac-aries": true, "zodiac-capricorn": true, "zodiac-gemini": true, "zodiac-leo": true,
	"zodiac-libra": true, "zodiac-pisces": true, "zodiac-sagittarius": true, "zodiac-scorpio": true,
	"zodiac-taurus": true, "zodiac-virgo": true, "zoom-in": true, "zoom-out": true,
}

func mapV7LucideIcon(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if mapped, ok := v7LucideRenameMap[lower]; ok {
		return "iconoven:" + mapped
	}
	if v7LucideVerbatimSet[lower] {
		return "iconoven:" + lower
	}
	return v7DefaultIconOvenIcon
}

func isJSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

func isJSIdentPart(b byte) bool {
	return isJSIdentStart(b) || (b >= '0' && b <= '9')
}

// scanV7SkillSource lexically walks a JavaScript skill module so comments and
// prose inside `body` / `description` string or template values are never
// altered, while rewriting:
//   - any non-prose string/template literal matching `lucide:<name>` (with
//     optional surrounding whitespace, matching packages/skills.Parse), and
//   - any `icon:` property whose bare string/template value is in v7LucideRenameMap.
//
// Both applyV7 and verifyV7 call this exact scanner so they can never disagree.
func scanV7SkillSource(src string) (rewritten string, hasLegacyLucide bool) {
	var out strings.Builder
	out.Grow(len(src))
	n := len(src)

	// pendingProp tracks the property key whose value is currently being read
	// (after seeing `<ident|"ident"|'ident'> :`). Cleared once the value token
	// completes or a delimiter `,` / `;` / `}` is encountered.
	pendingProp := ""
	lastIdentOrStr := ""

	for i := 0; i < n; {
		c := src[i]

		// Whitespace: copy verbatim without disturbing token state.
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			out.WriteByte(c)
			i++
			continue
		}

		// Line comment `// ...`
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			out.WriteString(src[start:i])
			continue
		}

		// Block comment `/* ... */`
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			out.WriteString(src[start:i])
			continue
		}

		// Property colon: promote lastIdentOrStr into pendingProp.
		if c == ':' {
			if lastIdentOrStr != "" {
				pendingProp = lastIdentOrStr
				lastIdentOrStr = ""
			}
			out.WriteByte(c)
			i++
			continue
		}

		// Delimiters end a property value expression.
		if c == ',' || c == ';' || c == '{' || c == '}' || c == '(' || c == ')' || c == '[' || c == ']' {
			pendingProp = ""
			lastIdentOrStr = ""
			out.WriteByte(c)
			i++
			continue
		}

		// String literal (`"..."` or `'...'`) or template literal (`` `...` ``).
		if c == '"' || c == '\'' || c == '`' {
			quote := c
			start := i
			i++
			hasInterpolation := false
			for i < n {
				ch := src[i]
				if ch == '\\' {
					i += 2
					if i > n {
						i = n
					}
					continue
				}
				if quote == '`' && ch == '$' && i+1 < n && src[i+1] == '{' {
					hasInterpolation = true
					i += 2
					depth := 1
					for i < n && depth > 0 {
						ic := src[i]
						if ic == '\\' {
							i += 2
							if i > n {
								i = n
							}
							continue
						}
						if ic == '"' || ic == '\'' || ic == '`' {
							iq := ic
							i++
							for i < n {
								if src[i] == '\\' {
									i += 2
									if i > n {
										i = n
									}
									continue
								}
								if src[i] == iq {
									i++
									break
								}
								i++
							}
							continue
						}
						if ic == '{' {
							depth++
						} else if ic == '}' {
							depth--
						}
						i++
					}
					continue
				}
				if ch == quote {
					i++
					break
				}
				i++
			}

			rawTok := src[start:i]
			inner := ""
			if len(rawTok) >= 2 && rawTok[len(rawTok)-1] == quote {
				inner = rawTok[1 : len(rawTok)-1]
			}

			// Look ahead (skipping whitespace) to see if this string is a property key (`"icon": ...`).
			nextNonWS := i
			for nextNonWS < n && (src[nextNonWS] == ' ' || src[nextNonWS] == '\t' || src[nextNonWS] == '\r' || src[nextNonWS] == '\n') {
				nextNonWS++
			}
			isPropKey := nextNonWS < n && src[nextNonWS] == ':' && pendingProp == "" && quote != '`'

			if isPropKey {
				lastIdentOrStr = inner
				out.WriteString(rawTok)
				continue
			}

			// Prose property values (`body`, `description`) are never rewritten.
			inProse := pendingProp == "body" || pendingProp == "description"
			if !inProse && !hasInterpolation && inner != "" {
				if sub := v7LucideValueRe.FindStringSubmatch(inner); len(sub) == 2 {
					hasLegacyLucide = true
					out.WriteByte(quote)
					out.WriteString(mapV7LucideIcon(sub[1]))
					out.WriteByte(quote)
					lastIdentOrStr = ""
					continue
				}
				if pendingProp == "icon" {
					if sub := v7BareValueRe.FindStringSubmatch(inner); len(sub) == 2 {
						lower := strings.ToLower(sub[1])
						if mapped, ok := v7LucideRenameMap[lower]; ok {
							out.WriteByte(quote)
							out.WriteString("iconoven:")
							out.WriteString(mapped)
							out.WriteByte(quote)
							lastIdentOrStr = ""
							continue
						}
					}
				}
			}

			out.WriteString(rawTok)
			lastIdentOrStr = ""
			continue
		}

		// Identifier token (possible property key like `icon:` or `body:`).
		if isJSIdentStart(c) {
			start := i
			i++
			for i < n && isJSIdentPart(src[i]) {
				i++
			}
			ident := src[start:i]
			out.WriteString(ident)
			if pendingProp == "" {
				lastIdentOrStr = ident
			} else {
				lastIdentOrStr = ""
			}
			continue
		}

		// Any other byte (`+`, `=`, `.`, numbers, etc.) — keep pendingProp intact
		// for `body: base.body + "..."` concatenations!
		lastIdentOrStr = ""
		out.WriteByte(c)
		i++
	}

	return out.String(), hasLegacyLucide
}

func rewriteV7SkillSource(src string) (string, bool) {
	out, _ := scanV7SkillSource(src)
	return out, out != src
}

func hasV7LegacyLucideIcon(src string) bool {
	_, has := scanV7SkillSource(src)
	return has
}

func isRegularV7SkillFile(e os.DirEntry) bool {
	return e.Type().IsRegular() && strings.HasSuffix(strings.ToLower(e.Name()), ".js")
}

func applyV7(slotDir string) error {
	skillsDir := filepath.Join(slotDir, "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !isRegularV7SkillFile(e) {
			continue
		}
		fullPath := filepath.Join(skillsDir, e.Name())
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		rewritten, changed := rewriteV7SkillSource(string(raw))
		if !changed {
			continue
		}
		if err := durable.Write(fullPath, []byte(rewritten)); err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
	}
	return nil
}

func verifyV7(slotDir string) error {
	skillsDir := filepath.Join(slotDir, "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !isRegularV7SkillFile(e) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(skillsDir, e.Name()))
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		if hasV7LegacyLucideIcon(string(raw)) {
			return fmt.Errorf("%s: legacy lucide: icon survived v7 migration", e.Name())
		}
	}
	return nil
}
