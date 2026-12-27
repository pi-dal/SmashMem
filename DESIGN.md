---
name: SmashMem desktop
description: Sunbeam for a native memory and provenance workbench.
colors:
  primary: "#ffcc00"
  on-primary: "#14110f"
  foreground: "#292824"
  background: "#f7f6f2"
  sidebar: "#f1f0eb"
  card: "#fcfbf8"
  border: "#deddd9"
  muted: "#66645d"
  background-dark: "#1c1c1a"
  foreground-dark: "#f2f1eb"
  sidebar-dark: "#191917"
  card-dark: "#262624"
  border-dark: "#363634"
  muted-dark: "#bbbab2"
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
    textColor: "{colors.on-primary}"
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
Follow the system appearance for the entire window. The rail, canvas, cards, inspector and overlays are related steps on one warm paper or graphite scale, not independent color schemes. The diagram shares the page canvas. Derive the border and control wells by mixing in the current ink. Use a lightly tinted selection surface, never an inversion of foreground and background. Use Sunbeam yellow for the primary action with ink-900 text in both modes. Do not change modes while navigating or recording a flow.

## Typography
Fraunces regular is for page titles. Use IBM Plex Sans for reading and controls, JetBrains Mono for code and anchors, and system fallback for other scripts. The embedded Latin faces are uncompressed from Fontsource Fraunces 5.3.2, IBM Plex Sans 5.3.1 and JetBrains Mono 5.3.1 (OFL).

## Layout
Reading pages center an 880 DIP column beside a resizable rail. Keep graph and API views full-width. Let action rows wrap before shrinking text. Keep the graph inspector separate from the canvas.

## Elevation & Depth
Flat navigation and in-flow rows; raised material for search, activity and compose panels. Home uses the local Ocean Reed (light) and Night Pines (dark) stills from @astrafoundry/design 0.3.0 (MIT). Tint the artwork with the current canvas. Use the same card and ink as the rest of the page for the brief and activity labels.

## Shapes
Use concentric corners: the 40 DIP Home stage has a 20 DIP inset and a 20 DIP inner radius. Use smaller surfaces and compact pill controls for lists.

## Components
Use Sunbeam PrimaryButton, Button, Face, Badge, PanelSurface and Segmented through the desktop adapter. Keep app-specific controls for text input, native menus, scroll views and graph interaction. Scope the raised material to the floating layer. Show the search keyboard hint only while the command modifier is held.

## Do's and Don'ts
Keep the M0, E and D labels and the write guard accessible. Never use color alone to assert visibility. Do not import timeline items into an automatic briefing or imply that search sends a prompt. Keep font and artwork notices in the app bundle.
