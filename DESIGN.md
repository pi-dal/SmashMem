---
name: SmashMem desktop
description: Sunbeam for a native memory and provenance workbench.
colors:
  primary: "#b48a4a"
  primary-dark: "#c49a58"
  focus: "#936d36"
  foreground: "#14110f"
  background: "#faf8f5"
  canvas: "#f5f3ef"
  card: "#ffffff"
  border: "#dfdad3"
  muted: "#6c6660"
  background-dark: "#090706"
  foreground-dark: "#faf8f5"
  canvas-dark: "#110f0d"
  card-dark: "#221e1b"
  border-dark: "#322d29"
  muted-dark: "#c0b9af"
typography:
  display: {fontFamily: Fraunces, fontSize: "40px", fontWeight: 400, letterSpacing: "-0.8px"}
  heading: {fontFamily: IBM Plex Sans, fontSize: "21px", fontWeight: 500}
  label: {fontFamily: IBM Plex Sans, fontSize: "14px", fontWeight: 500}
  code: {fontFamily: JetBrains Mono, fontSize: "12px", fontWeight: 400}
rounded:
  surface: "14px"
  action: "17px"
  stage: "40px"
spacing:
  inline: "6px"
  group: "22px"
  gutter: "32px"
components:
  button-primary:
    backgroundColor: "{colors.primary}"
    textColor: "{colors.foreground}"
    rounded: "{rounded.action}"
    padding: "0 14px"
    height: "34px"
  card:
    backgroundColor: "{colors.card}"
    rounded: "{rounded.surface}"
    padding: "18px 20px"
---

# SmashMem desktop

## Overview
Use AstraFoundry's [Sunbeam](https://astrafoundry.si/design) MyGo package, not a web view. The desktop renders real memory, execution, and source records. The native adapter is `cmd/smashmem-desktop/theme.go`.

## Colors
Use the package's light and dark palettes, with SmashMem's quieter ochre override (`#b48a4a` light, `#c49a58` dark) for primary actions. Use dark ink on the ochre action in both modes. Keep focus rings distinct from fills: darker ochre on light paper, the dark mode action color on dark surfaces. Selected tabs and navigation use ink or neutral surfaces. Status ink mixes semantic colors toward the foreground; keep the label. The graph uses canvas and canvas-dot.

## Typography
Fraunces regular is for page titles. Use IBM Plex Sans for reading and controls, JetBrains Mono for code and anchors, and system fallback for other scripts. The embedded Latin faces are uncompressed from Fontsource Fraunces 5.3.2, IBM Plex Sans 5.3.1 and JetBrains Mono 5.3.1 (OFL).

## Layout
Reading pages center an 880 DIP column beside a resizable rail. Keep graph and API views full-width. Let action rows wrap before shrinking text. Keep the graph inspector separate from the canvas.

## Elevation & Depth
Flat navigation and in-flow rows; raised material for search, activity and compose panels. The Home stage uses the local Night Pines still from @astrafoundry/design 0.3.0 (MIT), not a looping video. Use one white focus surface and a quiet activity chart on the image.

## Shapes
Use concentric corners: the 40 DIP Home stage has a 20 DIP inset and a 20 DIP inner radius. Use smaller surfaces and compact pill controls for lists.

## Components
Use the desktop primaryButton adapter for the custom ochre face, and Sunbeam Button, Face, Badge, PanelSurface and Segmented for the other controls. Keep app-specific controls for text input, native menus, scroll views and graph interaction. Scope the raised material to the floating layer. Show the search keyboard hint only while the command modifier is held.

## Do's and Don'ts
Keep the M0, E and D labels and the write guard accessible. Never use color alone to assert visibility. Do not import timeline items into an automatic briefing or imply that search sends a prompt. Keep font and artwork notices in the app bundle.
