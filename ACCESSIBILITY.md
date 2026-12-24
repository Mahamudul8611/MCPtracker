# Accessibility

We want people to be able to use MCPTRACKER with a keyboard, a screen reader, zoom or reduced motion. We use the
[Web Content Accessibility Guidelines (WCAG) 2.2](https://www.w3.org/TR/WCAG22/) level AA as a guide. The dashboard has
**not** had a full audit, and we do not claim that it conforms.

This page describes version 4.5.3 and is based on a review of the dashboard's code, not on testing with assistive technology.

## What is in place

* Page landmarks, headings, and names on form fields and most icon buttons.
* Approval requests and notifications are marked up to be announced by screen readers.
* A visible outline on buttons when you move with the keyboard, and a highlighted border on form fields.
* Shortcuts: `/` moves to search, and `Esc` closes the details and access token dialogs.
* Animations are turned off when your system asks for reduced motion.
* The layout adapts to narrow windows.

## Supported environments

The dashboard is a web page meant for current desktop and mobile browsers. No browser and screen reader combination has
been formally tested yet. The server's command line prints plain text.

## Known limitations

* Opening a dialog does not move keyboard focus into it, and focus is not kept inside it.
* `Esc` does not close the certificate trust dialog. Use its Cancel button.
* The dimmest gray text has a contrast of about 3.7:1 to 4.3:1, below the 4.5:1 that WCAG AA asks for.
* There is only a dark theme.
* Approval requests expire after a time limit, 45 seconds for requests from other agents and 120 seconds by default for AI dispatch. That may be too short for some people. An expired request is denied, so nothing runs.

## Report a barrier

Open an [accessibility report](https://github.com/Mahamudul8611/MCPtracker/issues/new?template=accessibility.yml). Tell us what you were
trying to do, what got in the way, and your browser and assistive technology if you want to share them. Issues are public.

## Contributing

When you change the dashboard, check that every control has a name, works with only a keyboard, and does not rely on color
alone. Update this page when you fix or find a limitation. See [CONTRIBUTING.md](CONTRIBUTING.md).
