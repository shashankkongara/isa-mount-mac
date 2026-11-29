// Counts StreamMount's on-screen windows without needing screen-recording or
// accessibility permission. Usage: xcrun swift window_check.swift
// Pair with: lsappinfo info -only name $(lsappinfo front)   (which app is in front)
import CoreGraphics
let list = CGWindowListCopyWindowInfo([.optionOnScreenOnly], kCGNullWindowID) as! [[String: Any]]
let mine = list.filter { ($0[kCGWindowOwnerName as String] as? String) == "StreamMount" && ($0[kCGWindowLayer as String] as? Int) == 0 }
print("StreamMount normal windows on screen:", mine.count)
