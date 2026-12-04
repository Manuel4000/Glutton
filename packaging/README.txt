Glutton @VERSION@
================

A download manager for web links, YouTube videos, magnet links and torrents.
It opens in its own window; closing the window quits it, and anything
unfinished carries on the next time you open it.

Starting it
-----------
Windows   Run Glutton-...-Setup.exe to install it (no administrator rights
          needed), or, from the portable zip, open Glutton.exe. Until
          releases are code-signed, SmartScreen may warn the first time:
          choose More info, then Run anyway.
macOS     Drag Glutton into Applications, then right-click it and choose Open
          the first time.
Linux     Install the .deb, or run ./glutton from the .tar.gz.

glutton-cli.exe (Windows) and glutton (Mac, Linux) also work in a terminal:
run them with --help.

Where it keeps its files
------------------------
Settings › About Glutton lists every folder Glutton uses and opens them.
Nothing is written anywhere else, apart from the downloads themselves.

Removing it
-----------
Delete the program, then the folders listed in Settings › About Glutton.

Checking your download
----------------------
Every release lists a SHA-256 checksum for each file in SHA256SUMS, and
GitHub records where each file was built. See the project page:
@HOMEPAGE@

MIT License. See LICENSE.txt.
