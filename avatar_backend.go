package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
)

// Read the same Address Book stores as the recipient directory. Contact images
// have a one-byte header for inline data or a UUID reference to an external file.
// Messages stores explicit group photos as attachments in the chat properties.
const readAvatars = `
require 'base64'
require 'json'
require 'open3'

def query(db, sql)
  out, status = Open3.capture2('/usr/bin/sqlite3', '-batch', '-bail', '-readonly', '-init', '/dev/null', '-json', db, sql, err: File::NULL)
  abort 'could not read avatar database' unless status.success?
  out.empty? ? [] : JSON.parse(out)
end

def address_key(value)
  value = value.strip
  return value.downcase if value.include?('@')
  return unless value.match?(/\A\+?[0-9[:space:]().-]+\z/)
  digits = value.delete('^0-9')
  return '+1' + digits if !value.start_with?('+') && digits.length == 10
  return '+' + digits if digits.match?(/\A1[0-9]{10}\z/) ||
    (value.start_with?('+') && digits.match?(/\A[2-9][0-9]{6,14}\z/))
end

def contact_photo(db, hex)
  data = [hex].pack('H*')
  case data.getbyte(0)
  when 1
    data = data.byteslice(1..-1)
  when 2
    key = data.byteslice(1, 36)
    return unless key.match?(/\A[0-9a-f-]{36}\z/i)
    store = '.' + File.basename(db, '.abcddb') + '_SUPPORT'
    file = File.join(File.dirname(db), store, '_EXTERNAL_DATA', key)
    return unless File.file?(file)
    data = File.binread(file)
  end
  data if data.start_with?("\xff\xd8".b, "\x89PNG".b, 'GIF87a', 'GIF89a')
end

def emit(ids, photo)
  puts JSON.generate(ids: ids, photo: Base64.strict_encode64(photo))
end

request = JSON.parse(ARGV.fetch(0))
direct = request.fetch('direct')
book = File.join(Dir.home, 'Library/Application Support/AddressBook')
Dir.glob(['AddressBook-v*.abcddb', 'Sources/*/AddressBook-v*.abcddb'], base: book).sort.each do |name|
  break if direct.empty?
  db = File.join(book, name)
  next unless File.readable?(db)
  addresses = query(db, <<~SQL)
    WITH addresses(owner, address) AS (
      SELECT ZOWNER, ZFULLNUMBER FROM ZABCDPHONENUMBER
      UNION ALL
      SELECT ZOWNER, ZADDRESS FROM ZABCDEMAILADDRESS
    )
    SELECT owner, address FROM addresses JOIN ZABCDRECORD ON Z_PK = owner
    WHERE address IS NOT NULL AND (length(ZTHUMBNAILIMAGEDATA) > 0 OR length(ZIMAGEDATA) > 0)
  SQL
  matches = addresses.group_by { |row| row.fetch('owner') }.transform_values do |rows|
    rows.map { |row| address_key(row.fetch('address')) }.uniq & direct.keys
  end.reject { |_, keys| keys.empty? }
  next if matches.empty?
  photos = query(db, <<~SQL)
    SELECT Z_PK AS id, hex(ZTHUMBNAILIMAGEDATA) AS thumb, hex(ZIMAGEDATA) AS full
    FROM ZABCDRECORD WHERE Z_PK IN (#{matches.keys.join(',')}) ORDER BY Z_PK
  SQL
  photos.each do |row|
    keys = matches.fetch(row.fetch('id')) & direct.keys
    next if keys.empty?
    photo = contact_photo(db, row.fetch('thumb')) || contact_photo(db, row.fetch('full'))
    emit(keys.flat_map { |key| direct.delete(key) }, photo) if photo
  end
end

groups = request.fetch('groups')
unless groups.empty?
  messages = File.join(Dir.home, 'Library/Messages')
  db = File.join(messages, 'chat.db')
  rows = query(db, <<~SQL)
    SELECT ROWID AS id, hex(properties) AS props FROM chat
    WHERE ROWID IN (#{groups.map { |id| Integer(id) }.join(',')}) AND instr(properties, 'groupPhotoGuid') > 0
  SQL
  ids = Hash.new { |h, key| h[key] = [] }
  rows.each do |row|
    props = [row.fetch('props')].pack('H*')
    guid, status = Open3.capture2('/usr/bin/plutil', '-extract', 'groupPhotoGuid', 'raw', '-o', '-', '-', stdin_data: props, binmode: true, err: File::NULL)
    ids[guid.strip] << row.fetch('id') if status.success?
  end
  unless ids.empty?
    guids = ids.keys.map { |guid| "'#{guid.gsub("'", "''")}'" }
    query(db, "SELECT guid, filename FROM attachment WHERE guid IN (#{guids.join(',')}) AND filename IS NOT NULL").each do |row|
      path = File.expand_path(row.fetch('filename'))
      next unless path.start_with?(File.join(messages, 'Attachments') + '/') && File.file?(path)
      emit(ids.fetch(row.fetch('guid')), File.binread(path))
    end
  end
end
`

// avatars omits chats without usable photos so the UI can show placeholders.
func (b backend) avatars(chats []chat) (map[int][]byte, error) {
	request := struct {
		Direct map[string][]int `json:"direct"`
		Groups []int            `json:"groups"`
	}{Direct: make(map[string][]int), Groups: []int{}}
	for _, c := range chats {
		if c.IsGroup {
			request.Groups = append(request.Groups, c.ID)
		} else if addr, err := normalizeAddress(c.Identifier); err == nil {
			request.Direct[addr] = append(request.Direct[addr], c.ID)
		}
	}
	photos := make(map[int][]byte)
	if len(request.Direct) == 0 && len(request.Groups) == 0 {
		return photos, nil
	}
	args, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	out, err := b.read("read chat avatars", "/usr/bin/ruby --disable-gems -e "+shellQuote(readAvatars)+" "+shellQuote(string(args)))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var row struct {
			IDs   []int
			Photo []byte
		}
		if err := dec.Decode(&row); err == io.EOF {
			return photos, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode chat avatars: %w", err)
		}
		src, _, err := image.Decode(bytes.NewReader(row.Photo))
		if err != nil {
			continue // Fall back for an unsupported or damaged photo.
		}
		var pngData bytes.Buffer
		if err := png.Encode(&pngData, cropAvatar(src)); err != nil {
			return nil, fmt.Errorf("encode chat avatar: %w", err)
		}
		for _, id := range row.IDs {
			photos[id] = pngData.Bytes()
		}
	}
}

func cropAvatar(src image.Image) image.Image {
	const size = 64
	const radius = size / 2.0
	bounds := src.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	origin := bounds.Min.Add(image.Pt((bounds.Dx()-side)/2, (bounds.Dy()-side)/2))
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			mask := min(1, radius+0.5-math.Hypot(float64(x)+0.5-radius, float64(y)+0.5-radius))
			if mask <= 0 {
				continue
			}
			x0, y0 := origin.X+x*side/size, origin.Y+y*side/size
			x1, y1 := max(x0+1, origin.X+(x+1)*side/size), max(y0+1, origin.Y+(y+1)*side/size)
			var r, g, b, a uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					sr, sg, sb, sa := src.At(sx, sy).RGBA()
					r, g, b, a = r+uint64(sr), g+uint64(sg), b+uint64(sb), a+uint64(sa)
				}
			}
			factor := mask / (257 * float64((x1-x0)*(y1-y0)))
			dst.SetRGBA(x, y, color.RGBA{R: uint8(float64(r)*factor + .5), G: uint8(float64(g)*factor + .5), B: uint8(float64(b)*factor + .5), A: uint8(float64(a)*factor + .5)})
		}
	}
	return dst
}
