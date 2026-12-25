# Release notes, one file each

Each release note is one file here, named after its id: `<id>.json`. Two branches that each add one
add two different files, so they never conflict. Add new notes here, not to `../entries.json`,
which holds the older ones and still loads.

```json
{
  "id": "example-note",
  "released": "2026-01-31",
  "title": "What people can do now",
  "summary": "A few plain sentences: what it is and where to find it.",
  "media": "example-note.png",
  "mediaAlt": "What the demo shows, for those who cannot see it"
}
```

The demo goes in `../media/`. Only notes and this README belong in this folder. The repository
README's What's New section has the rules and the order the notes are listed in.
