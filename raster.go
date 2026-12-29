package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"io"
)

// Apple Raster (URF) and PWG Raster are what phones and driverless print
// systems send. They share a compression scheme and differ in their headers.

const (
	urfMagic = "UNIRAST\x00"
	pwgMagic = "RaS2"
)

// maxKeptPixels bounds the label crops held while the rest of a job is read.
var maxKeptPixels = 200_000_000

const errRaster = userError("That raster print job is damaged or in an unsupported format.")

func isRaster(data []byte) bool {
	return bytes.HasPrefix(data, []byte(urfMagic)) || bytes.HasPrefix(data, []byte(pwgMagic))
}

type rasterHeader struct {
	w, h, dpi, bytesPerPixel int
	inverted                 bool // 0 means white, as in black-ink colour spaces
}

func labelsFromRaster(ctx context.Context, data []byte, emit func(*image.Gray) error) error {
	urf := bytes.HasPrefix(data, []byte(urfMagic))
	skip := len(pwgMagic)
	if urf {
		skip = len(urfMagic) + 4 // page count, which may be 0 when streaming
	}
	if len(data) < skip {
		return errRaster
	}
	r := bufio.NewReader(bytes.NewReader(data[skip:]))

	var hits []detection
	// Only crops that chooseLabels could still pick are kept: every clear
	// label, or else the best of the rest.
	crops := map[int]*image.Gray{}
	kept, anyClear, best := 0, false, -1
	for page := 0; ; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := readRasterHeader(r, urf)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if page >= maxPages {
			return userError("That print job has too many pages.")
		}
		img, err := readRasterPage(r, hdr)
		if err != nil {
			return err
		}
		if d, ok := findLabel(img, float64(hdr.dpi)); ok {
			d.page = page
			hits = append(hits, d)
			switch {
			case d.sure():
				if !anyClear {
					clear(crops)
					kept, anyClear = 0, true
				}
			case anyClear || (best >= 0 && d.Score <= hits[best].Score):
				continue
			default:
				clear(crops)
				kept, best = 0, len(hits)-1
			}
			crop := cropGray(img, d.Rect)
			if kept += len(crop.Pix); kept > maxKeptPixels {
				return userError("That print job is too large to process.")
			}
			crops[page] = crop
		}
	}
	if len(hits) == 0 {
		return errBlank
	}
	// Enlarged one at a time: together they could be many times the budget.
	for _, d := range chooseLabels(hits) {
		if err := emit(upscale(crops[d.page])); err != nil {
			return err
		}
		delete(crops, d.page)
	}
	return nil
}

// readRasterHeader returns io.EOF when there are no more pages.
func readRasterHeader(r io.Reader, urf bool) (rasterHeader, error) {
	size := 1796
	if urf {
		size = 32
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err == io.EOF {
		return rasterHeader{}, io.EOF
	} else if err != nil {
		return rasterHeader{}, errRaster
	}
	u32 := func(off int) int { return int(binary.BigEndian.Uint32(b[off:])) }

	var h rasterHeader
	var bpp, space int
	if urf {
		bpp, space = int(b[0]), int(b[1])
		h = rasterHeader{w: u32(12), h: u32(16), dpi: u32(20)}
	} else {
		h = rasterHeader{w: u32(372), h: u32(376), dpi: u32(276)}
		bpp, space = u32(388), u32(400)
		if u32(384) != 8 { // bits per colour
			return h, errRaster
		}
		h.inverted = space == 3
	}
	h.bytesPerPixel = bpp / 8
	if (bpp != 8 && bpp != 24) || h.w <= 0 || h.h <= 0 || h.w > maxPixels/h.h || h.dpi < 50 || h.dpi > 2400 {
		return h, errRaster
	}
	return h, nil
}

func readRasterPage(r *bufio.Reader, h rasterHeader) (*image.Gray, error) {
	img := image.NewGray(image.Rect(0, 0, h.w, h.h))
	px := make([]byte, h.bytesPerPixel)
	read := func() (uint8, error) {
		if _, err := io.ReadFull(r, px); err != nil {
			return 0, errRaster
		}
		v := px[0]
		if h.bytesPerPixel == 3 {
			v = uint8((299*int(px[0]) + 587*int(px[1]) + 114*int(px[2])) / 1000)
		}
		if h.inverted {
			v = 255 - v
		}
		return v, nil
	}
	for y := 0; y < h.h; {
		repeat, err := r.ReadByte()
		if err != nil {
			return nil, errRaster
		}
		row := img.Pix[y*img.Stride:][:h.w]
		for x := 0; x < h.w; {
			c, err := r.ReadByte()
			if err != nil {
				return nil, errRaster
			}
			switch {
			case c == 128: // the rest of the line is blank
				for ; x < h.w; x++ {
					row[x] = 255
				}
			case c < 128: // one pixel, repeated
				v, err := read()
				if err != nil {
					return nil, err
				}
				for n := int(c) + 1; n > 0 && x < h.w; n-- {
					row[x] = v
					x++
				}
			default: // literal pixels
				for n := 257 - int(c); n > 0; n-- {
					v, err := read()
					if err != nil {
						return nil, err
					}
					if x < h.w {
						row[x] = v
						x++
					}
				}
			}
		}
		for i := 1; i <= int(repeat) && y+i < h.h; i++ {
			copy(img.Pix[(y+i)*img.Stride:][:h.w], row)
		}
		y += int(repeat) + 1
	}
	return img, nil
}
