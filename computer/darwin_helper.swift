// Resident macOS helper for the computer backend (#621).
//
// Protocol: one JSON request per stdin line, one JSON response per stdout line,
// shaped {"result": <any>} or {"error": "<message>"}. This matches the Linux
// AT-SPI and Windows UI Automation helpers so the Go side speaks one dialect.
//
// Ops:
//   {"op":"capabilities"} -> {screen_recording, accessibility}
//   {"op":"capture"}      -> {width,height,scale,active_window,display_id,window_bounds,image_base64}
//   {"op":"observe"}      -> {window, nodes:[...], truncated}
//   {"op":"act", element_id, kind, element_action, text} -> {ok:true}
//   {"op":"perform", kind, x,y,end_x,end_y,delta_x,delta_y,button,click_count,duration_ms,text,keys} -> {ok:true}
//
// AX nodes use native AX vocabulary (AXButton, AXTextField, ...) and
// pattern-derived action names; the Go normalizer maps them to the contract.

import AppKit
import ApplicationServices
import CoreGraphics
import Foundation
import ImageIO
import UniformTypeIdentifiers

// Element handles indexed by the id shown to the model, rebuilt each observe.
var nodeMap: [String: AXUIElement] = [:]

func jsonString(_ value: Any) -> String {
    if let data = try? JSONSerialization.data(withJSONObject: value, options: []),
       let s = String(data: data, encoding: .utf8) {
        return s
    }
    return "{\"error\":\"failed to encode response\"}"
}

func axString(_ element: AXUIElement, _ attr: String) -> String {
    var value: CFTypeRef?
    if AXUIElementCopyAttributeValue(element, attr as CFString, &value) == .success,
       let s = value as? String {
        return s
    }
    return ""
}

func axBool(_ element: AXUIElement, _ attr: String) -> Bool {
    var value: CFTypeRef?
    if AXUIElementCopyAttributeValue(element, attr as CFString, &value) == .success,
       let b = value as? Bool {
        return b
    }
    return false
}

func axBounds(_ element: AXUIElement) -> [String: Int] {
    var posValue: CFTypeRef?
    var sizeValue: CFTypeRef?
    var point = CGPoint.zero
    var size = CGSize.zero
    if AXUIElementCopyAttributeValue(element, kAXPositionAttribute as CFString, &posValue) == .success {
        AXValueGetValue(posValue as! AXValue, .cgPoint, &point)
    }
    if AXUIElementCopyAttributeValue(element, kAXSizeAttribute as CFString, &sizeValue) == .success {
        AXValueGetValue(sizeValue as! AXValue, .cgSize, &size)
    }
    return ["x": Int(point.x), "y": Int(point.y), "width": Int(size.width), "height": Int(size.height)]
}

func axActions(_ element: AXUIElement) -> [String] {
    var names: CFArray?
    var out: [String] = []
    if AXUIElementCopyActionNames(element, &names) == .success, let arr = names as? [String] {
        for name in arr {
            switch name {
            case kAXPressAction as String: out.append("invoke")
            case "AXToggle": out.append("toggle")
            case "AXPick": out.append("select")
            case "AXShowMenu": out.append("invoke")
            case "AXIncrement", "AXDecrement": out.append("invoke")
            case "AXRaise": out.append("focus")
            default: break
            }
        }
    }
    // A settable AXValue on a text element means set_text is available.
    var settable: DarwinBoolean = false
    if AXUIElementIsAttributeSettable(element, kAXValueAttribute as CFString, &settable) == .success, settable.boolValue {
        out.append("set_text")
    }
    return out
}

func frontmostAppElement() -> (AXUIElement, String)? {
    guard let app = NSWorkspace.shared.frontmostApplication else { return nil }
    let appElement = AXUIElementCreateApplication(app.processIdentifier)
    var windowRef: CFTypeRef?
    var title = app.localizedName ?? ""
    if AXUIElementCopyAttributeValue(appElement, kAXFocusedWindowAttribute as CFString, &windowRef) == .success {
        let window = windowRef as! AXUIElement
        let wTitle = axString(window, kAXTitleAttribute as String)
        if !wTitle.isEmpty { title = wTitle }
        return (window, title)
    }
    return (appElement, title)
}

func observe() -> [String: Any] {
    nodeMap.removeAll()
    guard let (root, title) = frontmostAppElement() else {
        return ["window": "", "nodes": [], "truncated": false]
    }
    var records: [[String: Any]] = []
    var queue: [(AXUIElement, String, Int)] = [(root, "", 0)]
    var visits = 0
    var truncated = false

    while !queue.isEmpty {
        if records.count >= 200 || visits >= 1000 {
            truncated = true
            break
        }
        visits += 1
        let (element, parent, depth) = queue.removeFirst()
        let bounds = axBounds(element)
        let ident = "ax-\(records.count)"
        let role = axString(element, kAXRoleAttribute as String)
        var name = axString(element, kAXTitleAttribute as String)
        if name.isEmpty { name = axString(element, kAXDescriptionAttribute as String) }
        var settable: DarwinBoolean = false
        _ = AXUIElementIsAttributeSettable(element, kAXValueAttribute as CFString, &settable)
        let enabled = axBool(element, kAXEnabledAttribute as String)
        records.append([
            "id": ident,
            "parent_id": parent,
            "name": String(name.prefix(256)),
            "role": role,
            "bounds": bounds,
            "actions": axActions(element),
            "editable": settable.boolValue,
            "focusable": axBool(element, kAXFocusedAttribute as String) || settable.boolValue,
            "enabled": enabled,
        ])
        nodeMap[ident] = element
        if depth < 12 {
            var childrenRef: CFTypeRef?
            if AXUIElementCopyAttributeValue(element, kAXChildrenAttribute as CFString, &childrenRef) == .success,
               let children = childrenRef as? [AXUIElement] {
                for child in children.prefix(200) {
                    if queue.count >= 1000 { break }
                    queue.append((child, ident, depth + 1))
                }
            }
        }
    }
    return ["window": title, "nodes": records, "truncated": truncated]
}

func act(_ req: [String: Any]) throws -> [String: Any] {
    guard let id = req["element_id"] as? String, let element = nodeMap[id] else {
        throw HelperError.message("element_id is not in the latest accessibility observation")
    }
    let kind = req["kind"] as? String ?? ""
    switch kind {
    case "focus":
        AXUIElementPerformAction(element, "AXRaise" as CFString)
        AXUIElementSetAttributeValue(element, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        return ["ok": true]
    case "set_text":
        let text = req["text"] as? String ?? ""
        let status = AXUIElementSetAttributeValue(element, kAXValueAttribute as CFString, text as CFTypeRef)
        if status != .success { throw HelperError.message("element does not accept set_text") }
        return ["ok": true]
    case "invoke":
        let ea = req["element_action"] as? String ?? ""
        let axAction: String
        switch ea {
        case "toggle": axAction = "AXToggle"
        case "select": axAction = "AXPick"
        default: axAction = kAXPressAction as String
        }
        let status = AXUIElementPerformAction(element, axAction as CFString)
        if status != .success { throw HelperError.message("element does not support \(axAction)") }
        return ["ok": true]
    default:
        throw HelperError.message("unsupported accessibility action: \(kind)")
    }
}

func captureImage() throws -> [String: Any] {
    let displayID = CGMainDisplayID()
    guard let image = CGDisplayCreateImage(displayID) else {
        throw HelperError.message("screen capture failed (grant Screen Recording)")
    }
    let data = NSMutableData()
    guard let dest = CGImageDestinationCreateWithData(data, UTType.png.identifier as CFString, 1, nil) else {
        throw HelperError.message("cannot create PNG encoder")
    }
    CGImageDestinationAddImage(dest, image, nil)
    if !CGImageDestinationFinalize(dest) {
        throw HelperError.message("PNG encode failed")
    }
    let bounds = CGDisplayBounds(displayID)
    let scale = Double(image.width) / Double(max(1, Int(bounds.width)))
    var activeWindow = ""
    if let (_, title) = frontmostAppElement() { activeWindow = title }
    return [
        "width": image.width,
        "height": image.height,
        "scale": scale,
        "display_id": "\(displayID)",
        "active_window": activeWindow,
        "window_bounds": ["x": 0, "y": 0, "width": image.width, "height": image.height],
        "image_base64": (data as Data).base64EncodedString(),
    ]
}

func keyCode(for key: String) -> CGKeyCode? {
    let map: [String: CGKeyCode] = [
        "return": 36, "enter": 36, "tab": 48, "space": 49, "delete": 51, "backspace": 51,
        "escape": 53, "esc": 53, "left": 123, "right": 124, "down": 125, "up": 126,
        "home": 115, "end": 119, "pageup": 116, "pagedown": 121, "forwarddelete": 117,
        "cmd": 55, "command": 55, "shift": 56, "option": 58, "alt": 58, "control": 59, "ctrl": 59,
    ]
    return map[key.lowercased()]
}

func perform(_ req: [String: Any]) throws -> [String: Any] {
    let kind = req["kind"] as? String ?? ""
    let x = req["x"] as? Int ?? 0
    let y = req["y"] as? Int ?? 0
    let point = CGPoint(x: x, y: y)
    let button = req["button"] as? String ?? "left"
    let cgButton: CGMouseButton = button == "right" ? .right : (button == "middle" ? .center : .left)
    let downType: CGEventType = button == "right" ? .rightMouseDown : (button == "middle" ? .otherMouseDown : .leftMouseDown)
    let upType: CGEventType = button == "right" ? .rightMouseUp : (button == "middle" ? .otherMouseUp : .leftMouseUp)

    func post(_ type: CGEventType, _ at: CGPoint, clicks: Int) {
        if let ev = CGEvent(mouseEventSource: nil, mouseType: type, mouseCursorPosition: at, mouseButton: cgButton) {
            if clicks > 0 { ev.setIntegerValueField(.mouseEventClickState, value: Int64(clicks)) }
            ev.post(tap: .cghidEventTap)
        }
    }

    switch kind {
    case "move":
        post(.mouseMoved, point, clicks: 0)
    case "click", "double_click":
        let count = (req["click_count"] as? Int ?? 0) > 0 ? (req["click_count"] as! Int) : (kind == "double_click" ? 2 : 1)
        for i in 1...count {
            post(downType, point, clicks: i)
            post(upType, point, clicks: i)
        }
    case "drag":
        let end = CGPoint(x: req["end_x"] as? Int ?? 0, y: req["end_y"] as? Int ?? 0)
        post(downType, point, clicks: 1)
        post(.leftMouseDragged, end, clicks: 1)
        post(upType, end, clicks: 1)
    case "type":
        let text = req["text"] as? String ?? ""
        for scalar in text.unicodeScalars {
            if let ev = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: true) {
                var ch = UniChar(scalar.value & 0xFFFF)
                ev.keyboardSetUnicodeString(stringLength: 1, unicodeString: &ch)
                ev.post(tap: .cghidEventTap)
            }
            if let ev = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: false) {
                var ch = UniChar(scalar.value & 0xFFFF)
                ev.keyboardSetUnicodeString(stringLength: 1, unicodeString: &ch)
                ev.post(tap: .cghidEventTap)
            }
        }
    case "keypress":
        let keys = req["keys"] as? [String] ?? []
        var codes: [CGKeyCode] = []
        for k in keys {
            guard let code = keyCode(for: k) ?? asciiKeyCode(k) else {
                throw HelperError.message("unsupported key: \(k)")
            }
            codes.append(code)
        }
        for code in codes {
            CGEvent(keyboardEventSource: nil, virtualKey: code, keyDown: true)?.post(tap: .cghidEventTap)
        }
        for code in codes.reversed() {
            CGEvent(keyboardEventSource: nil, virtualKey: code, keyDown: false)?.post(tap: .cghidEventTap)
        }
    case "scroll":
        let dy = Int32(req["delta_y"] as? Int ?? 0)
        let dx = Int32(req["delta_x"] as? Int ?? 0)
        if let ev = CGEvent(scrollWheelEvent2Source: nil, units: .line, wheelCount: 2, wheel1: dy, wheel2: dx, wheel3: 0) {
            ev.post(tap: .cghidEventTap)
        }
    default:
        throw HelperError.message("unsupported action: \(kind)")
    }
    return ["ok": true]
}

// asciiKeyCode maps a single letter/digit to its US-layout virtual key.
func asciiKeyCode(_ key: String) -> CGKeyCode? {
    let letters: [String: CGKeyCode] = [
        "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9,
        "b": 11, "q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19,
        "3": 20, "4": 21, "6": 22, "5": 23, "9": 25, "7": 26, "8": 28, "0": 29,
        "o": 31, "u": 32, "i": 34, "p": 35, "l": 37, "j": 38, "k": 40, "n": 45, "m": 46,
    ]
    return letters[key.lowercased()]
}

enum HelperError: Error { case message(String) }

func handle(_ line: String) -> String {
    guard let data = line.data(using: .utf8),
          let req = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
          let op = req["op"] as? String else {
        return jsonString(["error": "invalid request"])
    }
    do {
        let result: Any
        switch op {
        case "capabilities":
            result = ["screen_recording": CGPreflightScreenCaptureAccess(), "accessibility": AXIsProcessTrusted()]
        case "capture":
            result = try captureImage()
        case "observe":
            result = observe()
        case "act":
            result = try act(req)
        case "perform":
            result = try perform(req)
        default:
            return jsonString(["error": "unknown op: \(op)"])
        }
        return jsonString(["result": result])
    } catch HelperError.message(let msg) {
        return jsonString(["error": msg])
    } catch {
        return jsonString(["error": "\(error)"])
    }
}

while let line = readLine(strippingNewline: true) {
    if line.trimmingCharacters(in: .whitespaces).isEmpty { continue }
    print(handle(line))
    fflush(stdout)
}
