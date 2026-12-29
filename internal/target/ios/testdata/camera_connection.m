// Physical iOS regression probe. Compile as the test app's main with the
// same frameworks and -fno-objc-arc as loupecamBuild, without a staged image.
// Require the success marker because devicectl can exit zero on a crash.
#import "../loupecam/loupecam.m"
#import "../loupecam/hardware.m"

int main(void) {
	@autoreleasepool {
		Class out = [AVCaptureOutput class];
		LCSwap(out, @selector(connectionWithMediaType:), @selector(lc_connectionWithMediaType:));
		LCSwap(out, @selector(connections), @selector(lc_connections));
		for (int i = 0; i < 100; ++i) {
			id weakOutput = nil, weakConnection = nil;
			AVCaptureConnection *held = nil;
			@autoreleasepool {
				AVCaptureOutput *output = i % 2 ? [AVCaptureVideoDataOutput new] : [AVCaptureMetadataOutput new];
				AVCaptureConnection *c = [output connectionWithMediaType:AVMediaTypeVideo];
				if (!c || !c.enabled || c.output != output || c != output.connections.firstObject) return 2;
				objc_storeWeak(&weakOutput, output);
				objc_storeWeak(&weakConnection, c);
				if (i % 4 >= 2) held = [c retain];
				[output release];
			}
			if (objc_loadWeak(&weakOutput) || held.output) return 3;
			[held release];
			if (objc_loadWeak(&weakConnection)) return 4;
		}
		fprintf(stderr, "Passed 100 camera connection releases\n");
	}
	return 0;
}
