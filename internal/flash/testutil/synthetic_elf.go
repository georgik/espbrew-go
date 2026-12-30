package testutil

import (
	"encoding/binary"
	"fmt"
	"sort"
)

// SyntheticELF builds minimal 32-bit little-endian ELF files in code, so
// tests never need binary fixtures in version control. The output is
// structurally valid for internal/flash's ELF parsers: a 52-byte ELF header,
// section data, section headers, and (optionally) a symbol table.
//
// ELF layout produced (all offsets 4-byte aligned):
//
//	[0]                ELF header (52 bytes)
//	[52..]             section data (in Section order)
//	[..]               .shstrtab data
//	[..]               .strtab data (only when Symbols is non-empty)
//	[..]               .symtab data (only when Symbols is non-empty)
//	[..]               section headers (40 bytes each)
type SyntheticELF struct {
	Entry    uint32 // e_entry
	Machine  uint16 // e_machine (94 = Xtensa, 243 = RISC-V)
	Sections []SyntheticSection
	Symbols  []SyntheticSymbol // name -> value; requires at least one section
}

// SyntheticSection is one section header + its data.
type SyntheticSection struct {
	Name   string
	Addr   uint32
	Data   []byte
	Type   uint32 // 1 = SHT_PROGBITS, 2 = SHT_SYMTAB, 3 = SHT_STRTAB
	Flags  uint32 // 0x2 = SHF_ALLOC
	Info   uint32 // sh_info (used by SHT_SYMTAB: index of the local-symbol boundary)
	Entsiz uint32 // sh_entsize
}

// SyntheticSymbol is one 16-byte ELF32 symbol table entry.
type SyntheticSymbol struct {
	Name  string
	Value uint32
	Info  byte // st_info; use 0x11 (GLOBAL|NOTYPE) for data symbols
	Shndx uint16
}

const (
	syntheticELFHeaderSize = 52
	syntheticShentsize     = 40
	syntheticSymentsize    = 16
)

// Build renders the ELF file bytes.
func (e SyntheticELF) Build() ([]byte, error) {
	if len(e.Sections) == 0 {
		return nil, fmt.Errorf("synthetic ELF needs at least one section")
	}
	for _, s := range e.Sections {
		if len(s.Name) > 31 {
			return nil, fmt.Errorf("section name %q too long (parser caps names at 32 bytes)", s.Name)
		}
	}
	if len(e.Symbols) > 0 {
		var hasStrtab bool
		for _, s := range e.Sections {
			if s.Type == 3 && s.Name == ".strtab" {
				hasStrtab = true
				break
			}
		}
		if !hasStrtab {
			return nil, fmt.Errorf("synthetic ELF with symbols needs a .strtab SHT_STRTAB section (.symtab is added automatically)")
		}
	}

	// Deterministic section order: user order, then (when symbols are
	// present) .symtab, then .shstrtab last. e_shstrndx is always the last
	// index, which keeps the ELF header field simple.
	sections := make([]SyntheticSection, len(e.Sections))
	copy(sections, e.Sections)
	if len(e.Symbols) > 0 {
		sections = append(sections,
			SyntheticSection{Name: ".symtab", Type: 2, Info: 1, Entsiz: syntheticSymentsize},
		)
	}
	sections = append(sections, SyntheticSection{Name: ".shstrtab", Type: 3})

	// Section name string table.
	shstrtab := []byte{0}
	shstrtabIdx := map[string]uint32{"": 0}
	for _, s := range sections {
		if _, ok := shstrtabIdx[s.Name]; ok {
			continue
		}
		shstrtabIdx[s.Name] = uint32(len(shstrtab))
		shstrtab = append(shstrtab, s.Name...)
		shstrtab = append(shstrtab, 0)
	}

	// Symbol string table + symtab data.
	var strtab []byte
	var symtab []byte
	strtabIdx := map[string]uint32{"": 0}
	if len(e.Symbols) > 0 {
		strtab = []byte{0}
		for _, sym := range e.Symbols {
			if _, ok := strtabIdx[sym.Name]; ok {
				continue
			}
			strtabIdx[sym.Name] = uint32(len(strtab))
			strtab = append(strtab, sym.Name...)
			strtab = append(strtab, 0)
		}
		for _, sym := range e.Symbols {
			entry := make([]byte, syntheticSymentsize)
			binary.LittleEndian.PutUint32(entry[0:4], strtabIdx[sym.Name])
			binary.LittleEndian.PutUint32(entry[4:8], sym.Value)
			entry[12] = sym.Info
			binary.LittleEndian.PutUint16(entry[14:16], sym.Shndx)
			symtab = append(symtab, entry...)
		}
	}

	// Lay out section data.
	offsets := make([]uint32, len(sections))
	pos := uint32(syntheticELFHeaderSize)
	for i, s := range sections {
		offsets[i] = pos
		switch s.Type {
		case 2:
			pos += uint32(len(symtab))
		case 3:
			if s.Name == ".strtab" {
				pos += uint32(len(strtab))
			} else {
				pos += uint32(len(s.Data))
			}
		default:
			pos += uint32(len(s.Data))
		}
		if pos%4 != 0 {
			pos += 4 - pos%4
		}
	}
	shstrtabOff := pos
	pos += uint32(len(shstrtab))
	if pos%4 != 0 {
		pos += 4 - pos%4
	}
	strtabOff, symtabOff := pos, pos
	if len(e.Symbols) > 0 {
		strtabOff = pos
		pos += uint32(len(strtab))
		if pos%4 != 0 {
			pos += 4 - pos%4
		}
		symtabOff = pos
		pos += uint32(len(symtab))
		if pos%4 != 0 {
			pos += 4 - pos%4
		}
	}
	shoff := pos

	total := shoff + uint32(len(sections))*syntheticShentsize
	data := make([]byte, total)

	copy(data, []byte{0x7F, 'E', 'L', 'F', 1, 1, 1}) // magic, ELFCLASS32, ELFDATA2LSB, EV_CURRENT
	binary.LittleEndian.PutUint16(data[16:18], 2)    // ET_EXEC
	binary.LittleEndian.PutUint16(data[18:20], e.Machine)
	binary.LittleEndian.PutUint32(data[20:24], 1) // e_version
	binary.LittleEndian.PutUint32(data[24:28], e.Entry)
	binary.LittleEndian.PutUint32(data[32:36], shoff)
	binary.LittleEndian.PutUint16(data[40:42], syntheticELFHeaderSize)
	binary.LittleEndian.PutUint16(data[46:48], syntheticShentsize)
	binary.LittleEndian.PutUint16(data[48:50], uint16(len(sections)))
	binary.LittleEndian.PutUint16(data[50:52], uint16(len(sections)-1)) // .shstrtab is the last section

	for i, s := range sections {
		off := offsets[i]
		var payload []byte
		switch s.Type {
		case 2:
			payload = symtab
		case 3:
			if s.Name == ".strtab" {
				payload = strtab
			} else {
				payload = s.Data
			}
		default:
			payload = s.Data
		}
		copy(data[off:], payload)
	}
	copy(data[shstrtabOff:], shstrtab)
	if len(e.Symbols) > 0 {
		copy(data[strtabOff:], strtab)
		copy(data[symtabOff:], symtab)
	}

	// Section headers, in section order (.shstrtab is already last).
	for i := range sections {
		s := sections[i]
		off := shoff + uint32(i)*syntheticShentsize
		nameIdx := shstrtabIdx[s.Name]
		shType, shFlags, shAddr, shSize := s.Type, s.Flags, s.Addr, uint32(len(s.Data))
		switch {
		case s.Name == ".shstrtab":
			shSize = uint32(len(shstrtab))
		case s.Type == 2:
			shSize = uint32(len(symtab))
		case s.Type == 3 && s.Name == ".strtab":
			shSize = uint32(len(strtab))
		}
		shOffset := offsets[i]
		if s.Name == ".shstrtab" {
			shOffset = shstrtabOff
		} else if s.Type == 3 && s.Name == ".strtab" {
			shOffset = strtabOff
		} else if s.Type == 2 {
			shOffset = symtabOff
		}

		binary.LittleEndian.PutUint32(data[off+0:off+4], nameIdx)
		binary.LittleEndian.PutUint32(data[off+4:off+8], shType)
		binary.LittleEndian.PutUint32(data[off+8:off+12], shFlags)
		binary.LittleEndian.PutUint32(data[off+12:off+16], shAddr)
		binary.LittleEndian.PutUint32(data[off+16:off+20], shOffset)
		binary.LittleEndian.PutUint32(data[off+20:off+24], shSize)
		if s.Type == 2 {
			// sh_link of .symtab points at the .strtab section index.
			for j := range sections {
				if sections[j].Type == 3 && sections[j].Name == ".strtab" {
					binary.LittleEndian.PutUint32(data[off+24:off+28], uint32(j))
					break
				}
			}
		}
		binary.LittleEndian.PutUint32(data[off+28:off+32], s.Info)
		binary.LittleEndian.PutUint32(data[off+32:off+36], 4) // sh_addralign
		binary.LittleEndian.PutUint32(data[off+36:off+40], s.Entsiz)
	}

	return data, nil
}

// SortedSymbolNames returns the symbol names in sorted order (deterministic
// test expectations).
func SortedSymbolNames(syms []SyntheticSymbol) []string {
	names := make([]string, len(syms))
	for i, s := range syms {
		names[i] = s.Name
	}
	sort.Strings(names)
	return names
}
