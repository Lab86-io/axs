//! Terminal screens and the decoder for the changes between them.

use std::fmt;
use std::sync::Arc;

use crate::error::{Fault, bad};
use crate::wire::varint;

// Limits on what the decoder accepts. The host is not trusted, and a few bytes
// can describe a very large screen.
const MAX_SIDE: usize = 1000;
const MAX_CELLS: usize = 250_000;
const MAX_LINES: usize = 8192; // in one history frame
const MAX_BATCH: usize = 200_000; // cells in one history frame
const MAX_CELL_TEXT: usize = 64;
const MAX_LINK: usize = 2 << 10;
const MAX_TITLE: usize = 1 << 10;
const MAX_IMAGE_ID: usize = 128;
const MAX_IMAGES: usize = 256;
const MAX_INFLATED: usize = 48 << 20;
const MAX_STYLES: usize = 1 << 20;

/// A color of text, background or underline.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Default)]
pub enum Color {
    /// The terminal's own color.
    #[default]
    Default,
    /// A color of the 256-color palette.
    Indexed(u8),
    /// Red, green and blue.
    Rgb(u8, u8, u8),
}

/// How a cell is underlined.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
#[non_exhaustive]
pub enum Underline {
    /// Not underlined.
    None,
    /// One line.
    Single,
    /// Two lines.
    Double,
    /// A wavy line.
    Curly,
    /// A dotted line.
    Dotted,
    /// A dashed line.
    Dashed,
}

/// How a cell looks.
#[derive(Debug, Clone, PartialEq, Eq, Hash, Default)]
pub struct Style {
    /// The color of the text.
    pub foreground: Color,
    /// The color behind the text.
    pub background: Color,
    /// The color of the underline. `Default` means the color of the text.
    pub underline_color: Color,
    /// The target of a link. Ask before you open it, because the host chose it.
    pub link: Option<Arc<str>>,
    attrs: u16,
}

impl Style {
    /// Bold text.
    pub fn bold(&self) -> bool {
        self.attrs & 1 != 0
    }
    /// Faint text.
    pub fn faint(&self) -> bool {
        self.attrs & 2 != 0
    }
    /// Italic text.
    pub fn italic(&self) -> bool {
        self.attrs & 4 != 0
    }
    /// Blinking text, slow or fast.
    pub fn blink(&self) -> bool {
        self.attrs & (8 | 16) != 0
    }
    /// Text and background colors trade places.
    pub fn reverse(&self) -> bool {
        self.attrs & 32 != 0
    }
    /// Text that must not be visible.
    pub fn hidden(&self) -> bool {
        self.attrs & 64 != 0
    }
    /// Text with a line through it.
    pub fn strikethrough(&self) -> bool {
        self.attrs & 128 != 0
    }
    /// The kind of underline.
    pub fn underline(&self) -> Underline {
        match self.attrs >> 8 {
            0 => Underline::None,
            2 => Underline::Double,
            3 => Underline::Curly,
            4 => Underline::Dotted,
            5 => Underline::Dashed,
            _ => Underline::Single,
        }
    }
}

/// The text of a cell. Nearly all of it fits in 4 bytes and needs no memory of
/// its own.
#[derive(Debug, Clone, PartialEq, Eq)]
enum Text {
    Short(u8, [u8; 4]),
    Long(Arc<str>),
}

impl Text {
    fn new(s: &str) -> Text {
        let mut b = [0; 4];
        match b.get_mut(..s.len()) {
            Some(to) => {
                to.copy_from_slice(s.as_bytes());
                Text::Short(s.len() as u8, b)
            }
            None => Text::Long(s.into()),
        }
    }
}

/// One cell of the grid.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Cell {
    /// How the cell looks.
    pub style: Style,
    text: Text,
    width: u8,
}

impl Cell {
    fn new(s: &str, width: u8, style: Style) -> Cell {
        Cell { style, text: Text::new(s), width }
    }

    fn blank() -> Cell {
        Cell::new(" ", 1, Style::default())
    }

    /// The character in the cell, with its accents. It never contains control
    /// characters. The right half of a wide character is empty.
    pub fn text(&self) -> &str {
        match &self.text {
            Text::Short(n, b) => std::str::from_utf8(&b[..usize::from(*n)]).unwrap_or_default(),
            Text::Long(s) => s,
        }
    }

    /// How many cells the character fills: 1, or 2 for a wide one. The cell to
    /// the right of a wide one has 0.
    pub fn width(&self) -> u8 {
        self.width
    }
}

/// One line of cells. Copies share the memory, and rows that did not change are
/// shared between screens.
#[derive(Clone, Eq)]
pub struct Row(Arc<[Cell]>);

impl Row {
    fn blank(n: usize) -> Row {
        Row(vec![Cell::blank(); n].into())
    }

    /// The cells from left to right.
    pub fn cells(&self) -> &[Cell] {
        &self.0
    }

    /// Tells quickly whether both are the same row in memory. If so, there is
    /// nothing to draw again.
    pub fn is_same(&self, other: &Row) -> bool {
        Arc::ptr_eq(&self.0, &other.0)
    }
}

impl PartialEq for Row {
    fn eq(&self, other: &Row) -> bool {
        self.is_same(other) || self.0 == other.0
    }
}

/// Writes the text of the row without the spaces at its end.
impl fmt::Display for Row {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let n = self.0.iter().rposition(|c| c.text() != " ").map_or(0, |i| i + 1);
        self.0[..n].iter().try_for_each(|c| f.write_str(c.text()))
    }
}

impl fmt::Debug for Row {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{:?}", self.to_string())
    }
}

/// What a program asked of its terminal. An application must act on most of
/// these when it turns keys and the mouse into input.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct Modes(u32);

impl Modes {
    fn bit(self, n: u32) -> bool {
        self.0 >> n & 1 != 0
    }
    /// The alternate screen is shown, which has no history.
    pub fn alternate_screen(self) -> bool {
        self.bit(1)
    }
    /// Cursor keys send `ESC O A` instead of `ESC [ A`.
    pub fn application_cursor(self) -> bool {
        self.bit(2)
    }
    /// The keypad sends its own sequences.
    pub fn application_keypad(self) -> bool {
        self.bit(3)
    }
    /// Pasted text must be put between `ESC [ 200 ~` and `ESC [ 201 ~`.
    pub fn bracketed_paste(self) -> bool {
        self.bit(4)
    }
    /// The program wants to know when the window gains or loses focus.
    pub fn focus_reports(self) -> bool {
        self.bit(5)
    }
    /// The program wants mouse clicks, in one of the four ways.
    pub fn mouse(self) -> bool {
        self.0 >> 6 & 0b1111 != 0
    }
    /// The program wants mouse movement while a button is held.
    pub fn mouse_drag(self) -> bool {
        self.bit(8)
    }
    /// The program wants all mouse movement.
    pub fn mouse_motion(self) -> bool {
        self.bit(9)
    }
    /// Mouse events use the SGR encoding.
    pub fn mouse_sgr(self) -> bool {
        self.bit(10)
    }
    /// The whole screen has its colors reversed.
    pub fn reversed(self) -> bool {
        self.bit(11)
    }
    /// All modes as the bits of section 8.5 of the protocol.
    pub fn bits(self) -> u32 {
        self.0
    }
}

/// Where the cursor is and how it looks.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[non_exhaustive]
pub struct Cursor {
    /// The column, from 0. It equals the width when the next character wraps.
    pub column: u16,
    /// The row, from 0.
    pub row: u16,
    /// Whether the cursor is shown.
    pub visible: bool,
    /// The shape, as in the DECSCUSR sequence: 0 to 6.
    pub shape: u8,
}

/// A picture on the grid.
#[derive(Debug, Clone, PartialEq, Eq)]
#[non_exhaustive]
pub struct Image {
    /// Names the content. Equal ids are equal pictures.
    pub id: String,
    /// Column and row of the top left corner. They may lie outside the screen.
    pub at: (i32, i32),
    /// Width and height in cells.
    pub size: (i32, i32),
    /// The part of the picture to show: x, y, width and height in pixels.
    pub source: (i32, i32, i32, i32),
    /// Pixels between the corner of the cell and the picture.
    pub offset: (i32, i32),
    /// Pictures with a higher layer cover the others.
    pub layer: i32,
}

/// The screen of a terminal at one moment. It never changes.
#[derive(Debug, Clone, PartialEq, Eq)]
#[non_exhaustive]
pub struct Screen {
    /// Columns.
    pub width: u16,
    /// Rows. This is also the length of `rows`.
    pub height: u16,
    /// The lines from top to bottom, each `width` cells long.
    pub rows: Vec<Row>,
    /// The cursor.
    pub cursor: Cursor,
    /// What the program asked of its terminal.
    pub modes: Modes,
    /// The flags of the kitty keyboard protocol that the program turned on.
    pub keyboard: u8,
    /// The window title. It has no control characters.
    pub title: String,
    /// How often the bell rang so far.
    pub bells: u64,
    /// How many lines have left the top of the screen so far.
    pub scrolled: u64,
    /// The pictures on the screen.
    pub images: Vec<Image>,
}

/// Writes the text of the screen, one line per row.
impl fmt::Display for Screen {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.rows.iter().enumerate().try_for_each(|(i, r)| if i == 0 { write!(f, "{r}") } else { write!(f, "\n{r}") })
    }
}

impl Screen {
    pub(crate) fn blank(width: u16, height: u16) -> Screen {
        Screen {
            width,
            height,
            rows: vec![Row::blank(width.into()); height.into()],
            cursor: Cursor { column: 0, row: 0, visible: true, shape: 0 },
            modes: Modes(0),
            keyboard: 0,
            title: String::new(),
            bells: 0,
            scrolled: 0,
            images: Vec::new(),
        }
    }

    /// Applies a change. Also returns how many cells the new screen does not
    /// share with this one, which is what it costs in memory.
    pub(crate) fn apply(&self, change: &[u8]) -> Result<(Screen, usize), Fault> {
        let raw = unpack(change)?;
        let d = &mut Decoder { b: &raw, styles: Vec::new() };
        let (w, h) = (d.max(MAX_SIDE)?, d.max(MAX_SIDE)?);
        if w == 0 || h == 0 || w * h > MAX_CELLS {
            return bad("a screen of an impossible size");
        }
        let (x, y) = (d.signed()?, d.signed()?);
        let modes = Modes(d.max(i32::MAX as usize)? as u32);
        let (shape, keyboard) = (d.byte()?, d.byte()?);
        let column = u16::try_from(x).ok().filter(|x| usize::from(*x) <= w);
        let row = u16::try_from(y).ok().filter(|y| usize::from(*y) < h);
        let (Some(column), Some(row), 0..=6) = (column, row, shape) else {
            return bad("an impossible cursor");
        };
        let mut to = Screen {
            width: w as u16,
            height: h as u16,
            rows: Vec::with_capacity(h),
            cursor: Cursor { column, row, visible: !modes.bit(0), shape },
            modes,
            keyboard,
            title: String::new(),
            bells: self.bells.wrapping_add(d.uint()?),
            scrolled: self.scrolled.wrapping_add(d.uint()?),
            images: Vec::new(),
        };
        let flags = d.byte()?;
        to.title = if flags & 1 != 0 { d.string(MAX_TITLE)?.to_owned() } else { self.title.clone() };
        to.images = if flags & 2 != 0 { d.images()? } else { self.images.clone() };

        let blank;
        let base = if (self.width, self.height) == (to.width, to.height) {
            &self.rows
        } else {
            blank = vec![Row::blank(w); h];
            &blank
        };
        let mut fresh = 0;
        while to.rows.len() < h {
            let v = d.uint()?;
            let y = to.rows.len();
            let n = usize::try_from(v >> 2).unwrap_or(usize::MAX);
            if n == 0 || n > h - y {
                return bad("a wrong number of rows");
            }
            match v & 3 {
                0 => to.rows.extend_from_slice(&base[y..y + n]),
                1 => {
                    let from = d.max(h - n)?;
                    to.rows.extend_from_slice(&base[from..from + n]);
                }
                2 if n == 1 => {
                    let mut cells = base[y].0.to_vec();
                    d.row(&mut cells)?;
                    to.rows.push(Row(cells.into()));
                    fresh += w;
                }
                _ => return bad("an unknown row operation"),
            }
        }
        Ok((to, fresh))
    }
}

/// Decodes a packed list of history lines.
pub(crate) fn lines(b: &[u8]) -> Result<Vec<Row>, Fault> {
    let raw = unpack(b)?;
    let d = &mut Decoder { b: &raw, styles: Vec::new() };
    let mut out = Vec::new();
    let mut cells = 0;
    for _ in 0..d.max(MAX_LINES)? {
        let n = d.max(d.b.len())?;
        let line = &mut Decoder { b: d.take(n)?, styles: Vec::new() };
        let width = line.max(MAX_SIDE)?;
        cells += width;
        if cells > MAX_BATCH {
            return bad("too much history at once");
        }
        let mut row = vec![Cell::blank(); width];
        line.row(&mut row)?;
        out.push(Row(row.into()));
    }
    Ok(out)
}

fn unpack(b: &[u8]) -> Result<Vec<u8>, Fault> {
    match b.split_first() {
        Some((0, raw)) => Ok(raw.to_vec()),
        Some((1, packed)) => miniz_oxide::inflate::decompress_to_vec_with_limit(packed, MAX_INFLATED)
            .or_else(|_| bad("damaged compression")),
        _ => bad("an unknown packing"),
    }
}

struct Decoder<'a> {
    b: &'a [u8],
    styles: Vec<Style>,
}

impl<'a> Decoder<'a> {
    fn uint(&mut self) -> Result<u64, Fault> {
        varint(&mut self.b).map_or_else(|| bad("a damaged number"), Ok)
    }

    fn max(&mut self, max: usize) -> Result<usize, Fault> {
        let v = self.uint()?;
        if v > max as u64 { bad("a number over its limit") } else { Ok(v as usize) }
    }

    fn signed(&mut self) -> Result<i32, Fault> {
        let v = self.uint()?;
        let v = (v >> 1) as i64 ^ -((v & 1) as i64); // zigzag
        i32::try_from(v).or_else(|_| bad("a number over its limit"))
    }

    fn byte(&mut self) -> Result<u8, Fault> {
        Ok(self.take(1)?[0])
    }

    fn take(&mut self, n: usize) -> Result<&'a [u8], Fault> {
        let Some((a, rest)) = self.b.split_at_checked(n) else { return bad("the data ends early") };
        self.b = rest;
        Ok(a)
    }

    /// Reads text. Refusing control characters is what keeps a host from sending
    /// escape sequences to the viewer's terminal.
    fn string(&mut self, max: usize) -> Result<&'a str, Fault> {
        let n = self.max(max)?;
        match std::str::from_utf8(self.take(n)?) {
            Ok(s) if !s.contains(char::is_control) => Ok(s),
            _ => bad("text with control characters"),
        }
    }

    fn color(&mut self) -> Result<Color, Fault> {
        let v = self.uint()?;
        let [_, r, g, b] = (v as u32).to_be_bytes();
        match v >> 24 {
            0 if v == 0 => Ok(Color::Default),
            1 if v & 0xff_ffff < 256 => Ok(Color::Indexed(b)),
            2 => Ok(Color::Rgb(r, g, b)),
            _ => bad("an unknown color"),
        }
    }

    fn style(&mut self) -> Result<Style, Fault> {
        let i = self.max(MAX_STYLES)?;
        if let Some(s) = self.styles.get(i) {
            return Ok(s.clone());
        }
        if i != self.styles.len() {
            return bad("an unknown style");
        }
        let (foreground, background, underline_color) = (self.color()?, self.color()?, self.color()?);
        let attrs = self.max(usize::from(u16::MAX))? as u16;
        let link = Some(self.string(MAX_LINK)?).filter(|s| !s.is_empty()).map(Arc::from);
        let s = Style { foreground, background, underline_color, link, attrs };
        self.styles.push(s.clone());
        Ok(s)
    }

    fn images(&mut self) -> Result<Vec<Image>, Fault> {
        let n = self.max(MAX_IMAGES)?;
        let one = |d: &mut Self| {
            let id = d.string(MAX_IMAGE_ID)?.to_owned();
            let mut v = [0; 11];
            for x in &mut v {
                *x = d.signed()?;
            }
            let [x, y, w, h, sx, sy, sw, sh, ox, oy, layer] = v;
            Ok(Image { id, at: (x, y), size: (w, h), source: (sx, sy, sw, sh), offset: (ox, oy), layer })
        };
        (0..n).map(|_| one(self)).collect()
    }

    /// Reads the runs that change a row.
    fn row(&mut self, cells: &mut [Cell]) -> Result<(), Fault> {
        let len = cells.len();
        let mut x = 0;
        let mut put = |x: &mut usize, c: Cell| {
            let w = usize::from(c.width);
            let Some(to) = cells.get_mut(*x..*x + w).filter(|_| w > 0) else { return bad("a row is too long") };
            if w == 2 {
                to[1] = Cell::new("", 0, c.style.clone());
            }
            to[0] = c;
            *x += w;
            Ok(())
        };
        for _ in 0..self.max(len)? {
            let v = self.uint()?;
            let skip = usize::try_from(v >> 2).unwrap_or(usize::MAX);
            if skip > len - x {
                return bad("a row is too long");
            }
            x += skip;
            let style = self.style()?;
            match v & 3 {
                0 => {
                    let s = self.string(4 * len)?;
                    if s.is_empty() {
                        return bad("an empty run");
                    }
                    for c in s.chars() {
                        put(&mut x, Cell::new(c.encode_utf8(&mut [0; 4]), 1, style.clone()))?;
                    }
                }
                1 => {
                    let n = self.max(len - x)?;
                    let s = self.string(4)?;
                    if s.chars().count() != 1 {
                        return bad("a run that repeats no single character");
                    }
                    let c = Cell::new(s, 1, style);
                    for _ in 0..n {
                        put(&mut x, c.clone())?;
                    }
                }
                2 => {
                    let w = self.max(2)? as u8;
                    let s = self.string(MAX_CELL_TEXT)?;
                    if s.is_empty() {
                        return bad("an empty cell");
                    }
                    put(&mut x, Cell::new(s, w, style))?;
                }
                _ => return bad("an unknown kind of run"),
            }
        }
        // A change may overwrite half of a wide character. Blank the other half.
        for x in 0..len {
            let alone = match cells[x].width {
                2 => cells.get(x + 1).is_none_or(|c| c.width != 0),
                0 => x == 0 || cells[x - 1].width != 2,
                _ => false,
            };
            if alone {
                cells[x] = Cell::new(" ", 1, cells[x].style.clone());
            }
        }
        Ok(())
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use std::collections::HashMap;

    use serde::Deserialize;

    use super::*;
    use crate::wire::sha256;

    fn unhex(s: &str) -> Vec<u8> {
        (0..s.len()).step_by(2).map(|i| u8::from_str_radix(&s[i..i + 2], 16).unwrap()).collect()
    }

    fn number(c: Color) -> u32 {
        match c {
            Color::Default => 0,
            Color::Indexed(i) => 1 << 24 | u32::from(i),
            Color::Rgb(r, g, b) => u32::from_be_bytes([2, r, g, b]),
        }
    }

    fn digest(rows: &[Row]) -> String {
        let mut all = String::new();
        for c in rows.iter().flat_map(|r| r.cells()) {
            let (s, link) = (&c.style, c.style.link.as_deref().unwrap_or(""));
            let colors = [s.foreground, s.background, s.underline_color].map(number);
            all += &format!("{}|{}|{}|{}|{}|{}|{link}\n", c.width, c.text(), colors[0], colors[1], colors[2], s.attrs);
        }
        sha256(all.as_bytes())
    }

    /// The vectors in the repository. A published crate does not contain them.
    #[test]
    fn conformance() {
        #[derive(Deserialize)]
        struct Frame {
            session: u32,
            seq: u32,
            base: u32,
            change: String,
            cursor: (u16, u16),
            title: String,
            modes: u32,
            text: String,
            cells: String,
        }
        #[derive(Deserialize)]
        struct Lines {
            lines: String,
            text: Vec<String>,
            cells: String,
        }
        #[derive(Deserialize)]
        struct Vectors {
            frames: Vec<Frame>,
            history: Vec<Lines>,
        }
        let Ok(b) = std::fs::read(concat!(env!("CARGO_MANIFEST_DIR"), "/../conformance/screen.json")) else {
            eprintln!("skipped: ../conformance/screen.json is not here");
            return;
        };
        let v: Vectors = serde_json::from_slice(&b).unwrap();
        assert!(v.frames.len() >= 96 && v.history.len() >= 4);
        let mut screens = HashMap::new();
        for f in &v.frames {
            screens.insert((f.session, 0), Screen::blank(1, 1));
            let (s, _) = screens[&(f.session, f.base)].apply(&unhex(&f.change)).unwrap();
            let at = format!("session {} frame {}", f.session, f.seq);
            assert_eq!((s.cursor.column, s.cursor.row), f.cursor, "{at}");
            assert_eq!((&s.title, s.modes.bits(), s.to_string()), (&f.title, f.modes, f.text.clone()), "{at}");
            assert_eq!(digest(&s.rows), f.cells, "{at}");
            screens.insert((f.session, f.seq), s);
        }
        for h in &v.history {
            let rows = lines(&unhex(&h.lines)).unwrap();
            assert_eq!(rows.iter().map(Row::to_string).collect::<Vec<_>>(), h.text);
            assert_eq!(digest(&rows), h.cells);
        }
        // Every prefix and many damaged copies must be refused or decoded, and never panic.
        for f in &v.frames {
            let base = &screens[&(f.session, f.base)];
            let mut b = unhex(&f.change);
            for n in 0..b.len() {
                base.apply(&b[..n]).ok();
                let was = b[n];
                for x in [0, 1, 0x7f, 0x80, 0xff, was ^ 1, was ^ 0x40] {
                    b[n] = x;
                    base.apply(&b).ok();
                }
                b[n] = was;
            }
        }
    }

    /// Writes changes by hand.
    #[derive(Default, Clone)]
    pub(crate) struct Enc(pub Vec<u8>);

    impl Enc {
        pub(crate) fn head(w: u64, h: u64) -> Enc {
            Enc(vec![0]).u(w).u(h).u(0).u(0).u(0).b(&[0, 0]).u(0).u(0).b(&[0])
        }
        pub(crate) fn u(mut self, mut v: u64) -> Enc {
            while v >= 0x80 {
                self.0.push(v as u8 | 0x80);
                v >>= 7;
            }
            self.0.push(v as u8);
            self
        }
        pub(crate) fn b(mut self, b: &[u8]) -> Enc {
            self.0.extend_from_slice(b);
            self
        }
        pub(crate) fn s(self, s: &str) -> Enc {
            self.u(s.len() as u64).b(s.as_bytes())
        }
        /// Starts a row with one run in the default style.
        pub(crate) fn run(self, kind: u64) -> Enc {
            self.u(1 << 2 | 2).u(1).u(kind).u(0).b(&[0, 0, 0, 0]).s("")
        }
    }

    fn try_one(e: Enc) -> Result<(Screen, usize), Fault> {
        Screen::blank(1, 1).apply(&e.0)
    }

    #[test]
    fn limits() {
        let ok = |e: Enc| try_one(e).is_ok();
        assert!(ok(Enc::head(4, 1).run(0).s("abcd")));
        assert!(!ok(Enc::head(4, 1).run(0).s("abcde")), "a row that is too long");
        assert!(!ok(Enc::head(0, 1)) && !ok(Enc::head(1, 0)), "no cells");
        assert!(!ok(Enc::head(1001, 1).u(4)), "a side over 1000");
        assert!(ok(Enc::head(1000, 250).u(250 << 2)), "the largest screen");
        assert!(!ok(Enc::head(1000, 251).u(251 << 2)), "a cell more");
        let mut bomb = Enc::head(1000, 1000);
        for _ in 0..1000 {
            bomb = bomb.u(1 << 2 | 2).u(0);
        }
        assert!(!ok(bomb), "a million cells");
        let e = "e\u{301}";
        assert!(ok(Enc::head(4, 1).run(2).u(1).s(e)));
        assert!(ok(Enc::head(4, 1).run(2).u(1).s(&"x".repeat(64))));
        assert!(!ok(Enc::head(4, 1).run(2).u(1).s(&"x".repeat(65))), "a cell over 64 bytes");
        assert!(!ok(Enc::head(4, 1).run(2).u(0).s("x")) && !ok(Enc::head(4, 1).run(2).u(3).s("x")), "strange widths");
        assert!(!ok(Enc::head(1, 1).run(2).u(2).s("漢")), "a wide character without room");
        assert!(!ok(Enc::head(4, 1).run(1).u(4).s("xy")), "a repeated pair");
        assert!(!ok(Enc::head(4, 1).run(1).u(5).s("x")), "repeated too often");
        assert!(!ok(Enc::head(4, 1).run(0).s("")) && !ok(Enc::head(4, 1).run(3)), "empty and unknown runs");
        assert!(!ok(Enc::head(4, 2).u(3 << 2)) && !ok(Enc::head(4, 2).u(0)), "too many rows, and none");
        assert!(!ok(Enc::head(4, 2).u(2 << 2 | 1).u(1)), "rows from outside the base");
        assert!(!ok(Enc::head(4, 2).u(2 << 2 | 2).u(0).u(0)), "two rows changed at once");
        assert!(!ok(Enc::head(4, 2).u(u64::MAX)), "a huge count");
        for t in ["\u{1b}[31m", "a\u{7f}", "\u{9b}31m", "\n", "\0"] {
            assert!(!ok(Enc::head(20, 1).run(0).s(t)), "{t:?}");
            assert!(!ok(Enc::head(20, 1).run(2).u(1).s(t)), "{t:?}");
        }
        assert!(!ok(Enc::head(4, 1).run(0).u(2).b(&[0xc3, 0x28])), "not UTF-8");
    }

    #[test]
    fn limits_of_titles_links_and_images() {
        let head = |flags| Enc(vec![0]).u(2).u(1).u(0).u(0).u(0).b(&[0, 0]).u(0).u(0).b(&[flags]);
        let title = |s: &str| try_one(head(1).s(s).u(4)).map(|x| x.0.title);
        assert_eq!(title("hello").unwrap(), "hello");
        assert!(title(&"x".repeat(1024)).is_ok() && title(&"x".repeat(1025)).is_err() && title("\u{7}").is_err());
        let link = |s: &str| {
            try_one(Enc::head(2, 1).u(6).u(1).u(0).u(0).b(&[0; 4]).s(s).s("ab"))
                .map(|x| x.0.rows[0].cells()[1].style.link.clone())
        };
        assert_eq!(link("http://x").unwrap().as_deref(), Some("http://x"));
        assert!(link(&"x".repeat(2048)).is_ok() && link(&"x".repeat(2049)).is_err() && link("a\u{1b}").is_err());
        let images = |n: u64, id: &str| {
            let e = (0..n).fold(head(2).u(n), |e, _| e.s(id).b(&[2; 11]));
            try_one(e.u(4)).map(|x| x.0.images.len())
        };
        assert_eq!(images(256, "x").unwrap(), 256);
        assert!(images(257, "x").is_err() && images(1, &"x".repeat(129)).is_err());
        let color = |c: u64| {
            try_one(Enc::head(1, 1).u(6).u(1).u(0).u(0).u(c).b(&[0; 3]).s("").s("a"))
                .map(|x| x.0.rows[0].cells()[0].style.foreground)
        };
        assert_eq!(color(1 << 24 | 7).unwrap(), Color::Indexed(7));
        assert_eq!(color(2 << 24 | 0x010203).unwrap(), Color::Rgb(1, 2, 3));
        assert!(
            color(1).is_err() && color(1 << 24 | 256).is_err() && color(3 << 24).is_err() && color(1 << 40).is_err()
        );
    }

    #[test]
    fn limits_of_history_and_compression() {
        let blank = |n: u64, w: u64| {
            let line = Enc::default().u(w).u(0).0;
            lines(&(0..n).fold(Enc(vec![0]).u(n), |e, _| e.u(line.len() as u64).b(&line)).0).map(|r| r.len())
        };
        assert_eq!(blank(200, 1000).unwrap(), 200);
        assert!(blank(201, 1000).is_err(), "too many cells");
        assert_eq!(blank(8192, 1).unwrap(), 8192);
        assert!(blank(8193, 1).is_err(), "too many lines");
        assert!(blank(1, 1001).is_err(), "too wide");
        let pack = |n| [vec![1], miniz_oxide::deflate::compress_to_vec(&vec![0; n], 6)].concat();
        assert_eq!(unpack(&pack(MAX_INFLATED)).unwrap().len(), MAX_INFLATED);
        assert!(unpack(&pack(MAX_INFLATED + 1)).is_err(), "a compression bomb");
        assert!(unpack(&[]).is_err() && unpack(&[2, 0]).is_err() && unpack(&[1, 0xff]).is_err());
    }

    #[test]
    fn half_of_a_wide_character_becomes_a_space() {
        let wide = try_one(Enc::head(4, 1).run(2).u(2).s("漢")).unwrap().0;
        assert_eq!(wide.rows[0].cells().iter().map(Cell::width).collect::<Vec<_>>(), [2, 0, 1, 1]);
        for (skip, want) in [(0, "x"), (1, " x")] {
            let next = Enc::head(4, 1).u(6).u(1).u(skip << 2).u(0).b(&[0; 4]).s("").s("x");
            let s = wide.apply(&next.0).unwrap().0;
            assert_eq!(s.to_string(), want);
            assert!(s.rows[0].cells().iter().all(|c| c.width() == 1));
        }
    }

    #[test]
    fn counters_from_the_host_may_wrap() {
        let e = Enc(vec![0]).u(1).u(1).u(0).u(0).u(0).b(&[0, 0]).u(u64::MAX).u(u64::MAX).b(&[0]).u(4);
        let once = try_one(e.clone()).unwrap().0;
        once.apply(&e.0).unwrap();
    }
}
