package hikvision

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

const alertPart = `<EventNotificationAlert version="2.0" xmlns="http://www.isapi.org/ver20/XMLSchema">
<ipAddress>192.168.20.206</ipAddress><portNo>80</portNo><protocol>HTTP</protocol>
<channelID>9</channelID><dateTime>2026-12-08T14:21:36+03:00</dateTime><activePostCount>1</activePostCount>
<eventType>linedetection</eventType><eventState>active</eventState><eventDescription>linedetection alarm</eventDescription>
<DetectionRegionList><DetectionRegionEntry><detectionTarget>human</detectionTarget></DetectionRegionEntry></DetectionRegionList>
</EventNotificationAlert>`

func TestReadAlertStreamMultipart(t *testing.T) {
	body := "--boundary\r\nContent-Type: application/xml; charset=\"UTF-8\"\r\nContent-Length: " + strconv.Itoa(len(alertPart)) + "\r\n\r\n" + alertPart +
		"\r\n--boundary\r\nContent-Type: image/jpeg\r\n\r\nJPEGDATA\r\n--boundary\r\nContent-Type: application/xml\r\n\r\n" +
		strings.Replace(strings.Replace(alertPart, "linedetection", "videoloss", 2), "active</eventState>", "inactive</eventState>", 1) + "\r\n--boundary--\r\n"
	var got []provider.DeviceEvent
	err := readAlertStream("multipart/mixed; boundary=boundary", strings.NewReader(body), wireClock{offset: 3 * time.Hour}, func(e provider.DeviceEvent) { got = append(got, e) })
	if err == nil {
		t.Fatal("end of stream must be reported as an error (reconnect)")
	}
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	e := got[0]
	if e.Type != "linedetection" || !e.Active || e.Channel != "9" || !e.Time.Equal(time.Date(2026, 12, 8, 11, 21, 36, 0, time.UTC)) || !strings.Contains(e.Detail, "human") {
		t.Fatalf("%+v", e)
	}
	if got[1].Type != "videoloss" || got[1].Active {
		t.Fatalf("%+v", got[1])
	}
	if ChannelKeyForEvent("9") != "ip:9" || ChannelKeyForEvent("0") != "" {
		t.Fatal("channel mapping")
	}
}

func TestReadAlertStreamBareXML(t *testing.T) {
	var got []provider.DeviceEvent
	_ = readAlertStream("application/xml", strings.NewReader(alertPart+"\n"+alertPart+"\n"), wireClock{}, func(e provider.DeviceEvent) { got = append(got, e) })
	if len(got) != 2 {
		t.Fatalf("%d", len(got))
	}
}

// Real capture from DS-9664NI-I16 V4.61.025: LF line endings, correct
// Content-Length, and the NVR closes without a closing boundary. Both parts
// (including the last) must be delivered.
func TestReadAlertStreamField(t *testing.T) {
	f, err := os.Open("testdata/alertstream_DS-9664NI-I16.raw.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var got []provider.DeviceEvent
	readAlertStream(`multipart/mixed;boundary=boundary`, f, wireClock{offset: 3 * time.Hour}, func(e provider.DeviceEvent) { got = append(got, e) })
	if len(got) != 2 {
		t.Fatalf("want 2 events, got %+v", got)
	}
	e := got[0]
	if e.Type != "vmd" || !e.Active || e.Channel != "1" || e.Detail != "Motion alarm" || !e.Time.Equal(time.Date(2026, 12, 8, 13, 6, 2, 0, time.UTC)) {
		t.Fatalf("%+v", e)
	}
}
