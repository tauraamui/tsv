# TSV speed demo: query and export from a live store.
#   cd ~/Videos/tsv-demo && vhs ~/src/tsv/docs/demo.tape
# Needs vhs (charm), ttyd, ffmpeg, and tsvctl on PATH. Uses today's footage,
# so re-check the times below against `tsvctl query -today` before recording.

Output tsv-demo.gif
Output tsv-demo.mp4

Set Shell bash
Set FontFamily "JetBrains Mono"
Set FontSize 18
Set Width 1500
Set Height 860
Set Padding 24
Set Theme "Catppuccin Mocha"
Set TypingSpeed 35ms
Set WaitPattern /❯ ?$/
Set WaitTimeout 60s

Hide
Type `export TSV_ROOT=/srv/cctv/tsv PS1='\[\e[1;35m\]❯ \[\e[0m\]' TIMEFORMAT=$'\e[1;32m⏱  %Rs\e[0m'; mkdir -p work && cd work && rm -f *.mp4 && clear`
Enter
Wait
Show

# The store: one 64 KiB-indexed file per camera per hour.
Type "# today's recording so far: its size on disk, and the hour files it is split into"
Enter
Wait
Sleep 1s
Type "du -sh $TSV_ROOT/cam1/*/ && ls $TSV_ROOT/cam1/*/"
Enter
Wait
Sleep 2.5s

# Every person today: only the 64 KiB search regions are read.
Type "time tsvctl query -kind person -today"
Enter
Wait
Sleep 4s

Type "time tsvctl query -kind vehicle -from 16:00 -to 16:30"
Enter
Wait
Sleep 4s

# A whole year: every hour is checked, but only hours with a file are read.
Type "time tsvctl query -kind person,vehicle -last 365d | tail -4"
Enter
Wait
Sleep 4s

# Seek: an instant straight to a keyframe's byte offset.
Type "time tsvctl at 16:15:50"
Enter
Wait
Sleep 3s

Type "clear"
Enter
Wait

# Export only the matching events, one chapter each.
Type "time tsvctl export -today -kind person -o people.mp4"
Enter
Wait
Sleep 3.5s

Type "time tsvctl export -kind vehicle -from 16:00 -to 16:30 -merge 10s -o cars.mp4"
Enter
Wait
Sleep 3.5s

# Every frame of a window, events or not. No re-encode.
Type "time tsvctl export -from 16:15:30 -to 16:16:30 -o parking.mp4"
Enter
Wait
Sleep 3s

Type "ls -lh *.mp4"
Enter
Wait
Sleep 4s
